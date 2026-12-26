package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaigndriver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/dispatcherheartbeat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Tests for the per-item awaiting block on the campaign status read
// (E88.4 / #4528). Every fixture uses acme/* repos (ADR-110).

func awaitStage(seq int, typ run.StageType, state run.StageState) *run.Stage {
	return &run.Stage{ID: uuid.New(), Sequence: seq, Type: typ, State: state}
}

func awaitRun(autoDispatch bool, runnerKind string) *run.Run {
	return &run.Run{ID: uuid.New(), State: run.StateRunning, AutoDispatch: autoDispatch, RunnerKind: runnerKind}
}

func TestClassifyCampaignItemAwaiting(t *testing.T) {
	marked := awaitRun(true, run.RunnerKindLocal)
	cases := []struct {
		name       string
		r          *run.Run
		stages     []*run.Stage
		wantKind   string
		wantReason string
		wantStage  int // index into stages; -1 = no stage fields
	}{
		{"marked local pending", marked, []*run.Stage{awaitStage(1, run.StageTypePlan, run.StageStatePending)}, awaitingKindHostDispatcher, awaitingReasonHostDispatch, 0},
		{"marked local awaiting_host_dispatch", marked, []*run.Stage{awaitStage(1, run.StageTypePlan, run.StageStateAwaitingHostDispatch)}, awaitingKindHostDispatcher, awaitingReasonHostDispatch, 0},
		{"unmarked local pending", awaitRun(false, run.RunnerKindLocal), []*run.Stage{awaitStage(1, run.StageTypePlan, run.StageStatePending)}, awaitingKindHuman, awaitingReasonOperatorDispatch, 0},
		{"marked github_actions pending", awaitRun(true, run.RunnerKindGitHubActions), []*run.Stage{awaitStage(1, run.StageTypePlan, run.StageStatePending)}, awaitingKindHuman, awaitingReasonOperatorDispatch, 0},
		{"dispatched", marked, []*run.Stage{awaitStage(1, run.StageTypeImplement, run.StageStateDispatched)}, awaitingKindSystem, awaitingReasonInFlight, 0},
		{"running", marked, []*run.Stage{awaitStage(1, run.StageTypeImplement, run.StageStateRunning)}, awaitingKindSystem, awaitingReasonInFlight, 0},
		{"awaiting_deployment", marked, []*run.Stage{awaitStage(1, run.StageTypeDeploy, run.StageStateAwaitingDeployment)}, awaitingKindSystem, awaitingReasonInFlight, 0},
		{"plan awaiting_approval", marked, []*run.Stage{awaitStage(1, run.StageTypePlan, run.StageStateAwaitingApproval)}, awaitingKindHuman, awaitingReasonGateApproval, 0},
		{"review awaiting_approval", marked, []*run.Stage{awaitStage(1, run.StageTypeReview, run.StageStateAwaitingApproval)}, awaitingKindHuman, awaitingReasonGateApproval, 0},
		{"awaiting_deploy_approval", marked, []*run.Stage{awaitStage(1, run.StageTypeDeploy, run.StageStateAwaitingDeployApproval)}, awaitingKindHuman, awaitingReasonDeployApproval, 0},
		{"awaiting_input", marked, []*run.Stage{awaitStage(1, run.StageTypePlan, run.StageStateAwaitingInput)}, awaitingKindHuman, awaitingReasonInput, 0},
		{"awaiting_scope_decision", marked, []*run.Stage{awaitStage(1, run.StageTypeImplement, run.StageStateAwaitingScopeDecision)}, awaitingKindHuman, awaitingReasonScopeDecision, 0},
		{"awaiting_children", marked, []*run.Stage{awaitStage(1, run.StageTypeImplement, run.StageStateAwaitingChildren)}, awaitingKindSystem, awaitingReasonChildren, 0},
		{"all stages terminal", marked, []*run.Stage{
			awaitStage(1, run.StageTypePlan, run.StageStateSucceeded),
			awaitStage(2, run.StageTypeImplement, run.StageStateSucceeded),
			awaitStage(3, run.StageTypeReview, run.StageStateSuperseded),
		}, awaitingKindSystem, awaitingReasonNoActiveStage, -1},
		// A category-C infrastructure park (#4426 implement): the run stays
		// running with implement failed and acceptance pending. The
		// host-dispatch marker refuses acceptance (earlier_stage_failed), so
		// the block is human/stage_retry on the FAILED stage, never
		// host_dispatch on the pending one.
		{"failed implement ahead of pending acceptance, marked local", marked, []*run.Stage{
			awaitStage(1, run.StageTypePlan, run.StageStateSucceeded),
			awaitStage(2, run.StageTypeImplement, run.StageStateFailed),
			awaitStage(3, run.StageTypeAcceptance, run.StageStatePending),
		}, awaitingKindHuman, awaitingReasonStageRetry, 1},
		{"failed implement ahead of pending acceptance, unmarked", awaitRun(false, run.RunnerKindLocal), []*run.Stage{
			awaitStage(1, run.StageTypePlan, run.StageStateSucceeded),
			awaitStage(2, run.StageTypeImplement, run.StageStateFailed),
			awaitStage(3, run.StageTypeAcceptance, run.StageStatePending),
		}, awaitingKindHuman, awaitingReasonStageRetry, 1},
		// #4356 acceptance park with no later stage: not no_active_stage.
		{"failed last stage on a live run", marked, []*run.Stage{
			awaitStage(1, run.StageTypePlan, run.StageStateSucceeded),
			awaitStage(2, run.StageTypeImplement, run.StageStateSucceeded),
			awaitStage(3, run.StageTypeAcceptance, run.StageStateFailed),
		}, awaitingKindHuman, awaitingReasonStageRetry, 2},
		// Earliest non-terminal by SEQUENCE, not slice order: the slice lists
		// the later pending review first.
		{"earliest non-terminal selection", marked, []*run.Stage{
			awaitStage(3, run.StageTypeReview, run.StageStatePending),
			awaitStage(1, run.StageTypePlan, run.StageStateSucceeded),
			awaitStage(2, run.StageTypeImplement, run.StageStateAwaitingApproval),
		}, awaitingKindHuman, awaitingReasonGateApproval, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyCampaignItemAwaiting(tc.r, tc.stages)
			if got.Kind != tc.wantKind || got.Reason != tc.wantReason {
				t.Fatalf("kind/reason = %s/%s, want %s/%s", got.Kind, got.Reason, tc.wantKind, tc.wantReason)
			}
			if got.RunID != tc.r.ID.String() {
				t.Fatalf("run_id = %q, want %s", got.RunID, tc.r.ID)
			}
			if got.NextStep == "" || got.NextStep != awaitingNextSteps[tc.wantReason] {
				t.Fatalf("next_step = %q, want the %s constant", got.NextStep, tc.wantReason)
			}
			if tc.wantStage < 0 {
				if got.StageID != "" || got.StageType != "" || got.StageState != "" {
					t.Fatalf("stage fields = %q/%q/%q, want none", got.StageID, got.StageType, got.StageState)
				}
				return
			}
			st := tc.stages[tc.wantStage]
			if got.StageID != st.ID.String() || got.StageType != string(st.Type) || got.StageState != string(st.State) {
				t.Fatalf("stage = %s/%s/%s, want %s/%s/%s", got.StageID, got.StageType, got.StageState, st.ID, st.Type, st.State)
			}
		})
	}
}

// awaitMarkerEntry builds a decision_required (or cleared) row for gate.
func awaitMarkerEntry(seq int64, category, gate string) *audit.Entry {
	return awaitDecisionMarkerEntry(seq, category, gate, "human_quorum_required", "approve")
}

// awaitDecisionMarkerEntry is awaitMarkerEntry with an explicit decision state
// and action.
func awaitDecisionMarkerEntry(seq int64, category, gate, state, action string) *audit.Entry {
	body, _ := json.Marshal(map[string]any{
		"campaign_id": uuid.NewString(), "issue_ref": "issue:1", "run_id": uuid.NewString(),
		"gate": gate, "decision_state": state, "action": action,
	})
	return &audit.Entry{Sequence: seq, Category: category, Timestamp: time.Unix(1_700_000_000+seq, 0).UTC(), Payload: body}
}

func TestOverlayCampaignItemAwaiting(t *testing.T) {
	r := awaitRun(true, run.RunnerKindLocal)
	runID := r.ID.String()
	gateStage := awaitStage(1, run.StageTypePlan, run.StageStateAwaitingApproval)
	inFlight := awaitStage(2, run.StageTypeImplement, run.StageStateRunning)
	children := awaitStage(2, run.StageTypeImplement, run.StageStateAwaitingChildren)
	reopened := awaitStage(1, run.StageTypePlan, run.StageStatePending)
	foreign := uuid.NewString()
	req := campaigndriver.CategoryCampaignGateDecisionRequired
	clr := campaigndriver.CategoryCampaignGateDecisionCleared
	runLevel := campaigndriver.GateRunLevel
	none := &campaignPendingAmendmentsPayload{Items: []campaignPendingAmendmentPayload{}}
	liveFor := func(id string, live bool) *campaignPendingAmendmentsPayload {
		return &campaignPendingAmendmentsPayload{Items: []campaignPendingAmendmentPayload{{ItemRunID: id, DecisionLive: live}}}
	}
	terminal := []*run.Stage{awaitStage(1, run.StageTypePlan, run.StageStateSucceeded)}
	implGate := awaitStage(2, run.StageTypeImplement, run.StageStateAwaitingApproval)

	cases := []struct {
		name            string
		stages          []*run.Stage
		readable        bool
		pending         *campaignPendingAmendmentsPayload
		markers, clears []*audit.Entry
		markerErr       error
		wantKind        string
		wantReason      string
		wantGate        string // "" = no decision
		wantState       string // "" = human_quorum_required
		wantAction      string // "" = approve
		wantWithheld    bool
		wantUnavailable bool
		wantLoad        bool
	}{
		{name: "matching stage marker shown", stages: []*run.Stage{gateStage}, readable: true, pending: none,
			markers:  []*audit.Entry{awaitMarkerEntry(4, req, gateStage.ID.String())},
			wantKind: awaitingKindHuman, wantReason: awaitingReasonGateApproval, wantGate: gateStage.ID.String(), wantLoad: true},
		{name: "run-level marker on a human gate keeps the reason", stages: []*run.Stage{gateStage}, readable: true, pending: none,
			markers:  []*audit.Entry{awaitMarkerEntry(4, req, runLevel)},
			wantKind: awaitingKindHuman, wantReason: awaitingReasonGateApproval, wantGate: runLevel, wantLoad: true},
		{name: "run-level marker on no_active_stage", stages: terminal, readable: true, pending: none,
			markers:  []*audit.Entry{awaitMarkerEntry(4, req, runLevel)},
			wantKind: awaitingKindHuman, wantReason: awaitingReasonRunDecision, wantGate: runLevel, wantLoad: true},
		{name: "run-level marker on in_flight", stages: []*run.Stage{inFlight}, readable: true, pending: none,
			markers:  []*audit.Entry{awaitMarkerEntry(4, req, runLevel)},
			wantKind: awaitingKindHuman, wantReason: awaitingReasonRunDecision, wantGate: runLevel, wantLoad: true},
		{name: "foreign-stage marker omitted", stages: []*run.Stage{gateStage}, readable: true, pending: none,
			markers:  []*audit.Entry{awaitMarkerEntry(4, req, foreign)},
			wantKind: awaitingKindHuman, wantReason: awaitingReasonGateApproval, wantLoad: true},
		// C2: the SAME stage reopened awaiting_approval -> pending (a fix-up)
		// before the driver cleared the marker hides the decision.
		{name: "same stage reopened to pending hides the marker", stages: []*run.Stage{reopened}, readable: true, pending: none,
			markers:  []*audit.Entry{awaitMarkerEntry(4, req, reopened.ID.String())},
			wantKind: awaitingKindHostDispatcher, wantReason: awaitingReasonHostDispatch, wantLoad: true},
		// The stage is STILL awaiting_approval, so only the cleared check hides it.
		{name: "marker followed by cleared omitted", stages: []*run.Stage{gateStage}, readable: true, pending: none,
			markers:  []*audit.Entry{awaitMarkerEntry(4, req, gateStage.ID.String())},
			clears:   []*audit.Entry{awaitMarkerEntry(5, clr, gateStage.ID.String())},
			wantKind: awaitingKindHuman, wantReason: awaitingReasonGateApproval, wantLoad: true},
		{name: "marker newer than cleared shown", stages: []*run.Stage{gateStage}, readable: true, pending: none,
			markers:  []*audit.Entry{awaitMarkerEntry(2, req, gateStage.ID.String()), awaitMarkerEntry(6, req, gateStage.ID.String())},
			clears:   []*audit.Entry{awaitMarkerEntry(5, clr, gateStage.ID.String())},
			wantKind: awaitingKindHuman, wantReason: awaitingReasonGateApproval, wantGate: gateStage.ID.String(), wantLoad: true},
		{name: "live amendment on in_flight", stages: []*run.Stage{inFlight}, readable: true, pending: liveFor(runID, true),
			wantKind: awaitingKindHuman, wantReason: awaitingReasonScopeAmendmentPending, wantLoad: true},
		// C3: a decomposed parent at awaiting_children whose child filed a
		// live amendment.
		{name: "live amendment on children", stages: []*run.Stage{children}, readable: true, pending: liveFor(runID, true),
			wantKind: awaitingKindHuman, wantReason: awaitingReasonScopeAmendmentPending, wantLoad: true},
		{name: "live amendment of another item run", stages: []*run.Stage{inFlight}, readable: true, pending: liveFor(uuid.NewString(), true),
			wantKind: awaitingKindSystem, wantReason: awaitingReasonInFlight, wantLoad: true},
		{name: "settled amendment is not live", stages: []*run.Stage{inFlight}, readable: true, pending: liveFor(runID, false),
			wantKind: awaitingKindSystem, wantReason: awaitingReasonInFlight, wantLoad: true},
		{name: "unreadable withholds with a current marker and a live amendment", stages: []*run.Stage{inFlight}, readable: false,
			pending: liveFor(runID, true), markers: []*audit.Entry{awaitMarkerEntry(4, req, runLevel)},
			wantKind: awaitingKindSystem, wantReason: awaitingReasonInFlight, wantWithheld: true},
		{name: "unreadable gate block keeps its classification", stages: []*run.Stage{gateStage}, readable: false,
			pending: nil, markers: []*audit.Entry{awaitMarkerEntry(4, req, gateStage.ID.String())},
			wantKind: awaitingKindHuman, wantReason: awaitingReasonGateApproval, wantWithheld: true},
		{name: "nil pending block is unavailable", stages: []*run.Stage{inFlight}, readable: true, pending: nil,
			wantKind: awaitingKindSystem, wantReason: awaitingReasonInFlight, wantUnavailable: true, wantLoad: true},
		{name: "truncated without this run is unavailable", stages: []*run.Stage{inFlight}, readable: true,
			pending:  &campaignPendingAmendmentsPayload{Items: []campaignPendingAmendmentPayload{{ItemRunID: uuid.NewString(), DecisionLive: true}}, Truncated: true},
			wantKind: awaitingKindSystem, wantReason: awaitingReasonInFlight, wantUnavailable: true, wantLoad: true},
		{name: "truncated listing this run's live amendment applies", stages: []*run.Stage{inFlight}, readable: true,
			pending:  &campaignPendingAmendmentsPayload{Items: []campaignPendingAmendmentPayload{{ItemRunID: runID, DecisionLive: true}}, Truncated: true},
			wantKind: awaitingKindHuman, wantReason: awaitingReasonScopeAmendmentPending, wantLoad: true},
		{name: "marker read error is unavailable", stages: []*run.Stage{gateStage}, readable: true, pending: none,
			markerErr: errors.New("audit down"),
			wantKind:  awaitingKindHuman, wantReason: awaitingReasonGateApproval, wantUnavailable: true, wantLoad: true},
		// #5477: the route_fixup server-check-only decision on the implement gate.
		{name: "server-check awaiting-human marker on the implement gate", stages: []*run.Stage{implGate}, readable: true, pending: none,
			markers:  []*audit.Entry{awaitDecisionMarkerEntry(4, req, implGate.ID.String(), "server_check_awaiting_human", "route_fixup")},
			wantKind: awaitingKindHuman, wantReason: awaitingReasonGateApproval, wantGate: implGate.ID.String(),
			wantState: "server_check_awaiting_human", wantAction: "route_fixup", wantLoad: true},
		{name: "malformed marker payload not shown", stages: []*run.Stage{gateStage}, readable: true, pending: none,
			markers:  []*audit.Entry{{Sequence: 4, Category: req, Payload: json.RawMessage(`{"gate":`)}},
			wantKind: awaitingKindHuman, wantReason: awaitingReasonGateApproval, wantLoad: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loaded := false
			got := overlayCampaignItemAwaiting(classifyCampaignItemAwaiting(r, tc.stages), tc.readable, tc.pending, func() (*awaitingMarker, error) {
				loaded = true
				if tc.markerErr != nil {
					return nil, tc.markerErr
				}
				return currentAwaitingMarker(tc.markers, tc.clears), nil
			})
			if got.Kind != tc.wantKind || got.Reason != tc.wantReason {
				t.Fatalf("kind/reason = %s/%s, want %s/%s", got.Kind, got.Reason, tc.wantKind, tc.wantReason)
			}
			if got.NextStep != awaitingNextSteps[tc.wantReason] {
				t.Fatalf("next_step = %q, want the %s constant", got.NextStep, tc.wantReason)
			}
			if got.DecisionWithheld != tc.wantWithheld || got.DecisionUnavailable != tc.wantUnavailable {
				t.Fatalf("withheld/unavailable = %v/%v, want %v/%v", got.DecisionWithheld, got.DecisionUnavailable, tc.wantWithheld, tc.wantUnavailable)
			}
			if loaded != tc.wantLoad {
				t.Fatalf("marker loaded = %v, want %v", loaded, tc.wantLoad)
			}
			if tc.wantGate == "" {
				if got.Decision != nil {
					t.Fatalf("decision = %+v, want none", got.Decision)
				}
				return
			}
			wantState, wantAction := tc.wantState, tc.wantAction
			if wantState == "" {
				wantState = "human_quorum_required"
			}
			if wantAction == "" {
				wantAction = "approve"
			}
			if got.Decision == nil || got.Decision.Gate != tc.wantGate ||
				got.Decision.DecisionState != wantState || got.Decision.Action != wantAction || got.Decision.RecordedAt.IsZero() {
				t.Fatalf("decision = %+v, want gate %s %s/%s", got.Decision, tc.wantGate, wantState, wantAction)
			}
		})
	}
}

// awaitingAuditFake serves seeded run-chain rows by (run, category) and
// records every ListForRunByCategory run id.
type awaitingAuditFake struct {
	audit.BaseFake
	mu      sync.Mutex
	rows    map[uuid.UUID][]*audit.Entry
	queried []uuid.UUID
	err     error
}

func newAwaitingAuditFake() *awaitingAuditFake {
	return &awaitingAuditFake{rows: map[uuid.UUID][]*audit.Entry{}}
}

func (a *awaitingAuditFake) seed(runID uuid.UUID, seq int64, category, gate string) {
	e := awaitMarkerEntry(seq, category, gate)
	a.mu.Lock()
	a.rows[runID] = append(a.rows[runID], e)
	a.mu.Unlock()
}

func (a *awaitingAuditFake) ListForRunByCategory(_ context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.queried = append(a.queried, runID)
	if a.err != nil {
		return nil, a.err
	}
	var out []*audit.Entry
	for _, e := range a.rows[runID] {
		if e.Category == category {
			out = append(out, e)
		}
	}
	return out, nil
}

func (a *awaitingAuditFake) queriedRuns() []uuid.UUID {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]uuid.UUID(nil), a.queried...)
}

// awaitingRunRepo adds a ListStagesForRun error knob to the pending-amendment
// run fake (whose ListRuns honours the lineage filters).
type awaitingRunRepo struct {
	*pendingAmendRunRepo
	stagesErr error
}

func (r *awaitingRunRepo) ListStagesForRun(ctx context.Context, runID uuid.UUID) ([]*run.Stage, error) {
	if r.stagesErr != nil {
		return nil, r.stagesErr
	}
	return r.pendingAmendRunRepo.ListStagesForRun(ctx, runID)
}

type awaitingFixture struct {
	s      *Server
	rr     *awaitingRunRepo
	au     *awaitingAuditFake
	c      *campaign.Campaign
	other  *campaign.Campaign
	host   *run.Run // marked local, plan pending
	manual *run.Run // unmarked local, plan pending
	gate   *run.Run // plan awaiting_approval with a current matching marker
	gateSt *run.Stage
	alien  *run.Run // another campaign's run carrying a marker
}

// newAwaitingFixture builds campaign C (acme/widgets) with three running
// items — host (marked local, plan pending), manual (unmarked local, plan
// pending) and gate (plan awaiting_approval, current matching marker) — and
// campaign O (acme/gadgets) whose run alien carries a current run-level
// marker.
func newAwaitingFixture(t *testing.T) *awaitingFixture {
	t.Helper()
	rr := &awaitingRunRepo{pendingAmendRunRepo: &pendingAmendRunRepo{orchestratorRepo: newOrchestratorRepo()}}
	cr := &holdCampaignRepo{fakeCampaignRepo: newFakeCampaignRepo()}
	ar := &pendingAmendAmendRepo{fakeScopeAmendmentRepo: newFakeScopeAmendmentRepo()}
	au := newAwaitingAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, CampaignRepo: cr, ScopeAmendmentRepo: ar, AuditRepo: au})
	t.Cleanup(s.waitHoldNotices)
	f := &awaitingFixture{s: s, rr: rr, au: au}
	mk := func(repo string, marked bool, state run.StageState) (*run.Run, *run.Stage) {
		r := seedPARun(rr.pendingAmendRunRepo, repo, nil, nil)
		r.AutoDispatch = marked
		r.RunnerKind = run.RunnerKindLocal
		st := rr.seedStage(r.ID, 1, state)
		return r, st
	}
	f.host, _ = mk("acme/widgets", true, run.StageStatePending)
	f.manual, _ = mk("acme/widgets", false, run.StageStatePending)
	f.gate, f.gateSt = mk("acme/widgets", true, run.StageStateAwaitingApproval)
	au.seed(f.gate.ID, 3, campaigndriver.CategoryCampaignGateDecisionRequired, f.gateSt.ID.String())
	f.c = cr.seedCampaignWithItems("acme/widgets", "issue:10", []*campaign.Item{
		{IssueRef: "issue:1", State: campaign.ItemStateRunning, RunID: idp(f.host.ID), Position: 0},
		{IssueRef: "issue:2", State: campaign.ItemStateRunning, RunID: idp(f.manual.ID), Position: 1},
		{IssueRef: "issue:3", State: campaign.ItemStateRunning, RunID: idp(f.gate.ID), Position: 2},
	})
	f.alien, _ = mk("acme/gadgets", true, run.StageStateRunning)
	au.seed(f.alien.ID, 2, campaigndriver.CategoryCampaignGateDecisionRequired, campaigndriver.GateRunLevel)
	f.other = cr.seedCampaignWithItems("acme/gadgets", "issue:70", []*campaign.Item{
		{IssueRef: "issue:7", State: campaign.ItemStateRunning, RunID: idp(f.alien.ID)},
	})
	return f
}

// statusItemsRaw decodes the status body's items as raw key maps, so absent
// keys are asserted on the wire rather than through zero values.
func statusItemsRaw(t *testing.T, w *httptest.ResponseRecorder) []map[string]json.RawMessage {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var body struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v\n%s", err, w.Body.String())
	}
	return body.Items
}

// statusAwaitingByRef returns each item's decoded awaiting block keyed by
// issue_ref (nil when the key is absent) and its raw key set.
func statusAwaitingByRef(t *testing.T, w *httptest.ResponseRecorder) (map[string]*campaignItemAwaitingPayload, map[string][]string) {
	t.Helper()
	out := map[string]*campaignItemAwaitingPayload{}
	keys := map[string][]string{}
	for _, it := range statusItemsRaw(t, w) {
		var ref string
		_ = json.Unmarshal(it["issue_ref"], &ref)
		raw, ok := it["awaiting"]
		if !ok {
			out[ref] = nil
			continue
		}
		var blk campaignItemAwaitingPayload
		if err := json.Unmarshal(raw, &blk); err != nil {
			t.Fatalf("decode awaiting: %v", err)
		}
		out[ref] = &blk
		var m map[string]json.RawMessage
		_ = json.Unmarshal(raw, &m)
		for k := range m {
			keys[ref] = append(keys[ref], k)
		}
		sort.Strings(keys[ref])
	}
	return out, keys
}

func TestCampaignStatus_Awaiting_ThroughHandler(t *testing.T) {
	f := newAwaitingFixture(t)
	got, keys := statusAwaitingByRef(t, callCampaignStatusAs(f.s, f.c.ID, gateViewReadIdentity()))
	host := got["issue:1"]
	if host == nil || host.Kind != awaitingKindHostDispatcher || host.Reason != awaitingReasonHostDispatch || host.RunID != f.host.ID.String() || host.Decision != nil {
		t.Fatalf("host item awaiting = %+v, want host_dispatcher/host_dispatch with no decision", host)
	}
	manual := got["issue:2"]
	if manual == nil || manual.Kind != awaitingKindHuman || manual.Reason != awaitingReasonOperatorDispatch {
		t.Fatalf("unmarked item awaiting = %+v, want human/operator_dispatch", manual)
	}
	gate := got["issue:3"]
	if gate == nil || gate.Kind != awaitingKindHuman || gate.Reason != awaitingReasonGateApproval ||
		gate.StageID != f.gateSt.ID.String() || gate.StageType != string(run.StageTypePlan) || gate.StageState != string(run.StageStateAwaitingApproval) {
		t.Fatalf("gate item awaiting = %+v, want human/gate_approval on the plan stage", gate)
	}
	if gate.Decision == nil || gate.Decision.Gate != f.gateSt.ID.String() || gate.Decision.DecisionState != "human_quorum_required" || gate.Decision.Action != "approve" {
		t.Fatalf("gate decision = %+v, want the matching marker", gate.Decision)
	}
	if gate.DecisionWithheld || gate.DecisionUnavailable {
		t.Fatalf("gate withheld/unavailable = %v/%v, want false/false", gate.DecisionWithheld, gate.DecisionUnavailable)
	}
	wantKeys := "decision,kind,next_step,reason,run_id,stage_id,stage_state,stage_type"
	if strings.Join(keys["issue:3"], ",") != wantKeys {
		t.Fatalf("gate awaiting keys = %v, want exactly %s", keys["issue:3"], wantKeys)
	}
	if strings.Join(keys["issue:1"], ",") != "kind,next_step,reason,run_id,stage_id,stage_state,stage_type" {
		t.Fatalf("host awaiting keys = %v", keys["issue:1"])
	}
}

// CF14 through the handler: the gate run's plan stage is STILL
// awaiting_approval and the marker names it, so the foreign-stage and C2
// checks both pass; only the later campaign_gate_decision_cleared row hides
// the decision (currentAwaitingMarker).
func TestCampaignStatus_Awaiting_ClearRowHidesDecisionOnParkedStage(t *testing.T) {
	f := newAwaitingFixture(t)
	f.au.seed(f.gate.ID, 4, campaigndriver.CategoryCampaignGateDecisionCleared, f.gateSt.ID.String())
	got, keys := statusAwaitingByRef(t, callCampaignStatusAs(f.s, f.c.ID, gateViewReadIdentity()))
	gate := got["issue:3"]
	if gate == nil || gate.Kind != awaitingKindHuman || gate.Reason != awaitingReasonGateApproval ||
		gate.StageID != f.gateSt.ID.String() || gate.StageState != string(run.StageStateAwaitingApproval) {
		t.Fatalf("gate item awaiting = %+v, want human/gate_approval on the still-parked plan stage", gate)
	}
	if gate.Decision != nil {
		t.Fatalf("gate decision = %+v, want none once a later cleared row follows the marker", gate.Decision)
	}
	if gate.DecisionWithheld || gate.DecisionUnavailable {
		t.Fatalf("gate withheld/unavailable = %v/%v, want false/false", gate.DecisionWithheld, gate.DecisionUnavailable)
	}
	if strings.Join(keys["issue:3"], ",") != "kind,next_step,reason,run_id,stage_id,stage_state,stage_type" {
		t.Fatalf("gate awaiting keys = %v, want no decision key", keys["issue:3"])
	}
}

// A run-bound mcp:run:<id> token WITH read:audit still never reads decision
// sources (mirrors TestCampaignStatus_PendingAmendmentsOmittedForRunBoundCaller).
func TestCampaignStatus_Awaiting_DecisionWithheld_RunBoundToken(t *testing.T) {
	f := newAwaitingFixture(t)
	id := Identity{Subject: "mcp:run:" + f.gate.ID.String(), TokenID: "tok-run", Scopes: []string{scopeGateViewRead}}
	assertAwaitingWithheld(t, f, id)
}

func TestCampaignStatus_Awaiting_DecisionWithheld_TokenWithoutReadAudit(t *testing.T) {
	f := newAwaitingFixture(t)
	assertAwaitingWithheld(t, f, Identity{Subject: "github:op", TokenID: "tok-x", Scopes: []string{"read:runs"}})
}

func assertAwaitingWithheld(t *testing.T, f *awaitingFixture, id Identity) {
	t.Helper()
	got, _ := statusAwaitingByRef(t, callCampaignStatusAs(f.s, f.c.ID, id))
	for _, ref := range []string{"issue:1", "issue:2", "issue:3"} {
		blk := got[ref]
		if blk == nil || !blk.DecisionWithheld || blk.Decision != nil || blk.DecisionUnavailable {
			t.Fatalf("%s awaiting = %+v, want decision_withheld with no decision", ref, blk)
		}
	}
	if gate := got["issue:3"]; gate.Kind != awaitingKindHuman || gate.Reason != awaitingReasonGateApproval {
		t.Fatalf("gate classification = %s/%s, want human/gate_approval unchanged", gate.Kind, gate.Reason)
	}
	if q := f.au.queriedRuns(); len(q) != 0 {
		t.Fatalf("decision marker reads = %v, want none for an unreadable caller", q)
	}
}

// Every marker read names an item's own linked run; the other campaign's run
// (which carries a current marker) is never queried or shown.
func TestCampaignStatus_Awaiting_AuditReadScopedToItemRuns(t *testing.T) {
	f := newAwaitingFixture(t)
	w := callCampaignStatusAs(f.s, f.c.ID, gateViewReadIdentity())
	_, _ = statusAwaitingByRef(t, w)
	itemRuns := map[uuid.UUID]bool{f.host.ID: true, f.manual.ID: true, f.gate.ID: true}
	q := f.au.queriedRuns()
	if len(q) == 0 {
		t.Fatal("no marker read issued; the scoping assertion would be vacuous")
	}
	seen := map[uuid.UUID]bool{}
	for _, id := range q {
		if !itemRuns[id] {
			t.Fatalf("marker read for run %s, not one of the campaign's item runs", id)
		}
		seen[id] = true
	}
	if len(seen) != len(itemRuns) {
		t.Fatalf("marker reads covered %d item runs, want %d", len(seen), len(itemRuns))
	}
	if strings.Contains(w.Body.String(), f.alien.ID.String()) {
		t.Fatalf("status leaked the other campaign's run:\n%s", w.Body.String())
	}
}

// Unstarted, terminal and run-terminal items, and the items-list route, keep
// their exact wire shape: no awaiting key.
func TestCampaignStatus_Awaiting_AbsentForUnstartedAndTerminal(t *testing.T) {
	f := newAwaitingFixture(t)
	done := seedPARun(f.rr.pendingAmendRunRepo, "acme/widgets", nil, nil)
	done.State = run.StateSucceeded
	f.rr.seedStage(done.ID, 1, run.StageStateSucceeded)
	liveRun := seedPARun(f.rr.pendingAmendRunRepo, "acme/widgets", nil, nil)
	f.rr.seedStage(liveRun.ID, 1, run.StageStateRunning)
	cr := f.s.cfg.CampaignRepo.(*holdCampaignRepo)
	c := cr.seedCampaignWithItems("acme/widgets", "issue:20", []*campaign.Item{
		{IssueRef: "issue:21", State: campaign.ItemStatePending, Position: 0},
		{IssueRef: "issue:22", State: campaign.ItemStateSucceeded, RunID: idp(liveRun.ID), Position: 1},
		{IssueRef: "issue:23", State: campaign.ItemStateRunning, RunID: idp(done.ID), Position: 2},
	})
	for _, it := range statusItemsRaw(t, callCampaignStatusAs(f.s, c.ID, gateViewReadIdentity())) {
		if _, ok := it["awaiting"]; ok {
			t.Fatalf("item %s carries awaiting, want the key absent", it["issue_ref"])
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+f.c.ID.String()+"/items", nil)
	req.SetPathValue("campaign_id", f.c.ID.String())
	f.s.handleListCampaignItems(w, injectIdentity(req, gateViewReadIdentity()))
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"awaiting"`) {
		t.Fatalf("items list = %d %s, want 200 with no awaiting key", w.Code, w.Body.String())
	}
}

func TestCampaignStatus_Awaiting_StageReadErrorOmitsBlock(t *testing.T) {
	f := newAwaitingFixture(t)
	f.rr.stagesErr = errors.New("stages down")
	items := statusItemsRaw(t, callCampaignStatusAs(f.s, f.c.ID, gateViewReadIdentity()))
	if len(items) != 3 {
		t.Fatalf("items = %d, want the status intact with 3 items", len(items))
	}
	for _, it := range items {
		if _, ok := it["awaiting"]; ok {
			t.Fatalf("item %s carries awaiting on a stage-read error, want it omitted", it["issue_ref"])
		}
	}
}

func TestCampaignStatus_Awaiting_RunReadErrorOmitsBlock(t *testing.T) {
	f := newAwaitingFixture(t)
	f.rr.getRunErr = errors.New("runs down")
	for _, it := range statusItemsRaw(t, callCampaignStatusAs(f.s, f.c.ID, gateViewReadIdentity())) {
		if _, ok := it["awaiting"]; ok {
			t.Fatalf("item %s carries awaiting on a run-read error, want it omitted", it["issue_ref"])
		}
	}
}

func TestCampaignStatus_Awaiting_MarkerReadErrorUnavailable(t *testing.T) {
	f := newAwaitingFixture(t)
	f.au.err = errors.New("audit down")
	got, _ := statusAwaitingByRef(t, callCampaignStatusAs(f.s, f.c.ID, gateViewReadIdentity()))
	gate := got["issue:3"]
	if gate == nil || !gate.DecisionUnavailable || gate.Decision != nil || gate.Reason != awaitingReasonGateApproval {
		t.Fatalf("gate awaiting = %+v, want decision_unavailable with no decision and the classification kept", gate)
	}
}

// With no audit repository wired, the decision source is unavailable, not
// absent.
func TestCampaignStatus_Awaiting_AuditUnwiredUnavailable(t *testing.T) {
	f := newAwaitingFixture(t)
	f.s.cfg.AuditRepo = nil
	got, _ := statusAwaitingByRef(t, callCampaignStatusAs(f.s, f.c.ID, gateViewReadIdentity()))
	if gate := got["issue:3"]; gate == nil || !gate.DecisionUnavailable || gate.Decision != nil {
		t.Fatalf("gate awaiting = %+v, want decision_unavailable", gate)
	}
}

// The terminal-run guard, isolated from the status handler's reconcile-on-read
// pass (which settles a running item whose run reached terminal before the
// block is built, masking the guard there).
func TestCampaignItemAwaitingForStatus_TerminalRunOmitted(t *testing.T) {
	f := newAwaitingFixture(t)
	done := seedPARun(f.rr.pendingAmendRunRepo, "acme/widgets", nil, nil)
	done.State = run.StateFailed
	f.rr.seedStage(done.ID, 1, run.StageStateRunning)
	it := &campaign.Item{IssueRef: "issue:9", State: campaign.ItemStateRunning, RunID: idp(done.ID)}
	if blk := f.s.campaignItemAwaitingForStatus(context.Background(), f.c, it, true, nil, nil, f.s.requestHoldViewer(context.Background())); blk != nil {
		t.Fatalf("awaiting = %+v for a terminal run, want nil", blk)
	}
	live := &campaign.Item{IssueRef: "issue:1", State: campaign.ItemStateRunning, RunID: idp(f.host.ID)}
	if blk := f.s.campaignItemAwaitingForStatus(context.Background(), f.c, live, true, nil, nil, f.s.requestHoldViewer(context.Background())); blk == nil {
		t.Fatal("awaiting = nil for a running run, want a block (the fixture must reach the guard)")
	}
}

// An unreadable or gate-less marker payload yields no current marker. Tested
// on currentAwaitingMarker directly: through the overlay, a zero-gate marker
// would also be dropped by the foreign-stage check, masking this guard.
func TestCurrentAwaitingMarker_UnreadablePayloadIsNone(t *testing.T) {
	req := campaigndriver.CategoryCampaignGateDecisionRequired
	for name, payload := range map[string]string{
		"truncated json": `{"gate":`,
		"no gate":        `{"decision_state":"human_quorum_required","action":"approve"}`,
	} {
		if m := currentAwaitingMarker([]*audit.Entry{{Sequence: 3, Category: req, Payload: json.RawMessage(payload)}}, nil); m != nil {
			t.Errorf("%s: marker = %+v, want none", name, m)
		}
	}
	good := awaitMarkerEntry(3, req, campaigndriver.GateRunLevel)
	if m := currentAwaitingMarker([]*audit.Entry{good}, nil); m == nil || m.Gate != campaigndriver.GateRunLevel || m.Sequence != 3 {
		t.Fatalf("well-formed marker = %+v, want gate run at sequence 3", m)
	}
}

// pauseNoopCampaignRepo gives the campaign fake the one CampaignStore method it
// lacks, so the REAL campaigndriver.Ticker can drive it.
type pauseNoopCampaignRepo struct {
	*fakeCampaignRepo
}

func (r *pauseNoopCampaignRepo) PauseCampaignItem(_ context.Context, id uuid.UUID, _ campaign.PauseReason) (*campaign.Item, error) {
	return r.GetCampaignItem(context.Background(), id)
}

// neverStarter fails the test if the Ticker tries to start a run: the fixture's
// only item is already running.
type neverStarter struct{ t *testing.T }

func (n neverStarter) StartCampaignRun(context.Context, *campaign.Item, *campaign.Campaign) (*run.Run, error) {
	n.t.Errorf("StartCampaignRun called; the fixture's only item is already running")
	return nil, errors.New("not expected")
}

// gateActorFunc adapts a func to campaigndriver.GateActor.
type gateActorFunc func(ctx context.Context, runRow *run.Run) (campaigndriver.GateActionOutcome, error)

func (f gateActorFunc) DriveRunGate(ctx context.Context, runRow *run.Run) (campaigndriver.GateActionOutcome, error) {
	return f(ctx, runRow)
}

// TestCampaignDriver_ServerCheckAwaitingHuman_StatusRendersDecision is the
// #5477 cross-boundary test (R3a): the REAL campaign Ticker drives a run whose
// settled implement round left only a server-check concern through
// DriveCampaignRunGate, records one campaign_gate_decision_required marker,
// and the REAL campaign status read renders it on the item's awaiting block.
func TestCampaignDriver_ServerCheckAwaitingHuman_StatusRendersDecision(t *testing.T) {
	repo := &autoDriveRepo{driveE2ERepo: &driveE2ERepo{fakeRepo: newFakeRepo()}}
	au := newAuditFake()
	cr := newFakeConcernRepo()
	camps := &pauseNoopCampaignRepo{fakeCampaignRepo: newFakeCampaignRepo()}
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      repo,
		AuditRepo:    au,
		ConcernRepo:  cr,
		CampaignRepo: camps.fakeCampaignRepo,
		ApprovalRepo: newFakeApprovalRepo(),
		Orchestrator: &orchestrator.Orchestrator{Runs: repo},
	})
	runID, stages := startAutoDriveRun(t, s, repo)
	plan, impl := stages[0], stages[1]
	plan.State = run.StageStateSucceeded
	impl.State = run.StageStateAwaitingApproval
	seedSettledImplementRound(t, au, runID, planreview.VerdictApprove)
	sc := seedServerCheckConcern(t, cr, runID, impl.ID, concern.StageKindImplement, "high", "leaked-token")
	c := camps.seedCampaignWithItems("acme/widgets", "issue:10", []*campaign.Item{
		{IssueRef: "issue:1", State: campaign.ItemStateRunning, RunID: idp(runID), Position: 0},
	})

	tk := &campaigndriver.Ticker{
		Campaigns: camps,
		Runs:      repo,
		Starter:   neverStarter{t: t},
		Audit:     au,
		GateActor: gateActorFunc(func(ctx context.Context, runRow *run.Run) (campaigndriver.GateActionOutcome, error) {
			return s.DriveCampaignRunGate(ctx, runRow, campaignOperatorIdentity(), nil, nil)
		}),
	}
	tk.Tick(context.Background())

	markers, err := au.ListForRunByCategory(context.Background(), runID, campaigndriver.CategoryCampaignGateDecisionRequired)
	if err != nil {
		t.Fatalf("list markers: %v", err)
	}
	if len(markers) != 1 {
		t.Fatalf("%d campaign_gate_decision_required rows on the run chain, want exactly 1", len(markers))
	}
	var payload map[string]any
	if err := json.Unmarshal(markers[0].Payload, &payload); err != nil {
		t.Fatalf("decode marker: %v", err)
	}
	var keys []string
	for k := range payload {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if got := strings.Join(keys, ","); got != "action,campaign_id,decision_state,gate,issue_ref,run_id" {
		t.Fatalf("marker payload keys = %s, want exactly action,campaign_id,decision_state,gate,issue_ref,run_id (no Note, so no concern ids)", got)
	}
	if payload["decision_state"] != "server_check_awaiting_human" || payload["gate"] != impl.ID.String() || payload["action"] != "route_fixup" {
		t.Fatalf("marker payload = %v, want server_check_awaiting_human/route_fixup keyed on the implement stage %s", payload, impl.ID)
	}

	got, _ := statusAwaitingByRef(t, callCampaignStatusAs(s, c.ID, gateViewReadIdentity()))
	blk := got["issue:1"]
	if blk == nil || blk.Kind != awaitingKindHuman || blk.Reason != awaitingReasonGateApproval {
		t.Fatalf("awaiting = %+v, want human/gate_approval", blk)
	}
	if blk.Decision == nil || blk.Decision.DecisionState != "server_check_awaiting_human" ||
		blk.Decision.Action != "route_fixup" || blk.Decision.Gate != impl.ID.String() {
		t.Fatalf("awaiting decision = %+v, want server_check_awaiting_human/route_fixup on gate %s", blk.Decision, impl.ID)
	}
	if n := countAudit(au, CategoryStageFixupTriggered); n != 0 {
		t.Errorf("%d %s entries, want 0", n, CategoryStageFixupTriggered)
	}
	if st := concernStateOf(t, cr, sc.ID); st != concern.StateRaised {
		t.Errorf("server-check concern state = %s, want raised", st)
	}
}

// TestCampaignDriver_ArchitecturalDecision_StatusRendersDecision is the #5265
// cross-boundary test: the REAL campaign Ticker drives a run whose plan gate
// has a clean dual review and a plan declaring a new_architectural_decision
// through DriveCampaignRunGate and AutoDriveRunGate over a wired artifact
// store, records one campaign_gate_decision_required marker, and the REAL
// campaign status read renders it on the item's awaiting block. The control
// subtest's undeclared plan records no marker and auto-approves.
func TestCampaignDriver_ArchitecturalDecision_StatusRendersDecision(t *testing.T) {
	type fixture struct {
		s         *Server
		au        *auditFake
		runID     uuid.UUID
		planStage *run.Stage
		campaign  *campaign.Campaign
	}
	drive := func(t *testing.T, planJSON []byte) fixture {
		t.Helper()
		repo := &autoDriveRepo{driveE2ERepo: &driveE2ERepo{fakeRepo: newFakeRepo()}}
		au := newAuditFake()
		camps := &pauseNoopCampaignRepo{fakeCampaignRepo: newFakeCampaignRepo()}
		arts := newFakeArtifactRepo()
		s := New(Config{
			Addr:         "127.0.0.1:0",
			RunRepo:      repo,
			AuditRepo:    au,
			ConcernRepo:  newFakeConcernRepo(),
			ArtifactRepo: arts,
			CampaignRepo: camps.fakeCampaignRepo,
			ApprovalRepo: newFakeApprovalRepo(),
			Orchestrator: &orchestrator.Orchestrator{Runs: repo},
		})
		runID, stages := startAutoDriveRun(t, s, repo)
		planStage := stages[0]
		seedCleanPlanApproval(t, au, runID)
		seedStandardPlanArtifact(t, arts, planStage.ID, planJSON)
		c := camps.seedCampaignWithItems("acme/widgets", "issue:10", []*campaign.Item{
			{IssueRef: "issue:1", State: campaign.ItemStateRunning, RunID: idp(runID), Position: 0},
		})
		tk := &campaigndriver.Ticker{
			Campaigns: camps,
			Runs:      repo,
			Starter:   neverStarter{t: t},
			Audit:     au,
			GateActor: gateActorFunc(func(ctx context.Context, runRow *run.Run) (campaigndriver.GateActionOutcome, error) {
				return s.DriveCampaignRunGate(ctx, runRow, campaignOperatorIdentity(), nil, nil)
			}),
		}
		tk.Tick(context.Background())
		return fixture{s: s, au: au, runID: runID, planStage: planStage, campaign: c}
	}

	t.Run("declared", func(t *testing.T) {
		f := drive(t, withNADPlanJSON(t, validPlanBytes(t)))
		markers, err := f.au.ListForRunByCategory(context.Background(), f.runID, campaigndriver.CategoryCampaignGateDecisionRequired)
		if err != nil {
			t.Fatalf("list markers: %v", err)
		}
		if len(markers) != 1 {
			t.Fatalf("%d campaign_gate_decision_required rows on the run chain, want exactly 1", len(markers))
		}
		var payload map[string]any
		if err := json.Unmarshal(markers[0].Payload, &payload); err != nil {
			t.Fatalf("decode marker: %v", err)
		}
		var keys []string
		for k := range payload {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if got := strings.Join(keys, ","); got != "action,campaign_id,decision_state,gate,issue_ref,run_id" {
			t.Fatalf("marker payload keys = %s, want exactly action,campaign_id,decision_state,gate,issue_ref,run_id", got)
		}
		if payload["decision_state"] != "architectural_decision_awaiting_captain" || payload["gate"] != f.planStage.ID.String() || payload["action"] != "approve" {
			t.Fatalf("marker payload = %v, want architectural_decision_awaiting_captain/approve keyed on the plan stage %s", payload, f.planStage.ID)
		}

		got, _ := statusAwaitingByRef(t, callCampaignStatusAs(f.s, f.campaign.ID, gateViewReadIdentity()))
		blk := got["issue:1"]
		if blk == nil || blk.Kind != awaitingKindHuman || blk.Reason != awaitingReasonGateApproval {
			t.Fatalf("awaiting = %+v, want human/gate_approval", blk)
		}
		if blk.Decision == nil || blk.Decision.DecisionState != "architectural_decision_awaiting_captain" ||
			blk.Decision.Action != "approve" || blk.Decision.Gate != f.planStage.ID.String() {
			t.Fatalf("awaiting decision = %+v, want architectural_decision_awaiting_captain/approve on gate %s", blk.Decision, f.planStage.ID)
		}
		if n := countAudit(f.au, "approval_submitted"); n != 0 {
			t.Errorf("approval_submitted entries = %d, want 0", n)
		}
		if f.planStage.State != run.StageStateAwaitingApproval {
			t.Errorf("plan stage = %q, want still awaiting_approval", f.planStage.State)
		}
	})

	t.Run("control", func(t *testing.T) {
		f := drive(t, validPlanBytes(t))
		markers, err := f.au.ListForRunByCategory(context.Background(), f.runID, campaigndriver.CategoryCampaignGateDecisionRequired)
		if err != nil {
			t.Fatalf("list markers: %v", err)
		}
		if len(markers) != 0 {
			t.Fatalf("%d campaign_gate_decision_required rows, want 0 for an undeclared plan", len(markers))
		}
		if f.planStage.State != run.StageStateSucceeded {
			t.Errorf("plan stage = %q, want succeeded (auto-approved)", f.planStage.State)
		}
	})
}

// holdErrAwaitingAudit fails ONLY the dispatch-hold category reads, so the
// decision-marker read still succeeds and cannot mask the hold-read arm.
type holdErrAwaitingAudit struct{ *awaitingAuditFake }

func (a holdErrAwaitingAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if category == CategoryRunDispatchHoldSet || category == CategoryRunDispatchHoldCleared {
		return nil, errors.New("hold read down")
	}
	return a.awaitingAuditFake.ListForRunByCategory(ctx, runID, category)
}

// TestCampaignItemAwaiting_DispatchHeld (E110.50 / #5486): a readable caller
// sees the item run's effective dispatch hold. A waiting-on-dispatch block
// (host_dispatch) and a parent at awaiting_children switch to
// human/dispatch_held; a running stage keeps system/in_flight but carries the
// block; an unreadable caller gets no hold read; a hold read error sets
// decision_unavailable.
func TestCampaignItemAwaiting_DispatchHeld(t *testing.T) {
	ctx := context.Background()
	item := func(r *run.Run) *campaign.Item {
		return &campaign.Item{IssueRef: "issue:x", State: campaign.ItemStateRunning, RunID: idp(r.ID)}
	}
	mk := func(f *awaitingFixture, state run.StageState) *run.Run {
		r := seedPARun(f.rr.pendingAmendRunRepo, "acme/widgets", nil, nil)
		r.AutoDispatch = true
		r.RunnerKind = run.RunnerKindLocal
		f.rr.seedStage(r.ID, 1, state)
		return r
	}
	t.Run("pending stage of a marked run reads dispatch_held", func(t *testing.T) {
		f := newAwaitingFixture(t)
		f.au.seed(f.host.ID, 9, CategoryRunDispatchHoldSet, "")
		blk := f.s.campaignItemAwaitingForStatus(ctx, f.c, item(f.host), true, nil, nil, f.s.requestHoldViewer(context.Background()))
		if blk == nil || blk.Kind != awaitingKindHuman || blk.Reason != awaitingReasonDispatchHeld ||
			blk.NextStep != awaitingNextSteps[awaitingReasonDispatchHeld] || blk.DispatchHold == nil ||
			blk.DispatchHold.HeldRunID != f.host.ID.String() || blk.DispatchHold.Inherited {
			t.Fatalf("awaiting = %+v", blk)
		}
		if !strings.Contains(blk.NextStep, "fishhawk_hold_dispatch") {
			t.Fatalf("next_step = %q, want it to name fishhawk_hold_dispatch", blk.NextStep)
		}
	})
	t.Run("unmarked run's operator_dispatch reads dispatch_held", func(t *testing.T) {
		f := newAwaitingFixture(t)
		f.au.seed(f.manual.ID, 9, CategoryRunDispatchHoldSet, "")
		blk := f.s.campaignItemAwaitingForStatus(ctx, f.c, item(f.manual), true, nil, nil, f.s.requestHoldViewer(context.Background()))
		if blk == nil || blk.Reason != awaitingReasonDispatchHeld || blk.DispatchHold == nil {
			t.Fatalf("awaiting = %+v", blk)
		}
	})
	t.Run("parent at awaiting_children reads dispatch_held", func(t *testing.T) {
		f := newAwaitingFixture(t)
		p := mk(f, run.StageStateAwaitingChildren)
		f.au.seed(p.ID, 9, CategoryRunDispatchHoldSet, "")
		blk := f.s.campaignItemAwaitingForStatus(ctx, f.c, item(p), true, nil, nil, f.s.requestHoldViewer(context.Background()))
		if blk == nil || blk.Kind != awaitingKindHuman || blk.Reason != awaitingReasonDispatchHeld || blk.DispatchHold == nil {
			t.Fatalf("awaiting = %+v", blk)
		}
	})
	t.Run("running stage keeps in_flight and carries the block", func(t *testing.T) {
		f := newAwaitingFixture(t)
		r := mk(f, run.StageStateRunning)
		f.au.seed(r.ID, 9, CategoryRunDispatchHoldSet, "")
		blk := f.s.campaignItemAwaitingForStatus(ctx, f.c, item(r), true, nil, nil, f.s.requestHoldViewer(context.Background()))
		if blk == nil || blk.Kind != awaitingKindSystem || blk.Reason != awaitingReasonInFlight || blk.DispatchHold == nil {
			t.Fatalf("awaiting = %+v", blk)
		}
	})
	t.Run("unreadable caller gets no hold read", func(t *testing.T) {
		f := newAwaitingFixture(t)
		f.au.seed(f.host.ID, 9, CategoryRunDispatchHoldSet, "")
		blk := f.s.campaignItemAwaitingForStatus(ctx, f.c, item(f.host), false, nil, nil, f.s.requestHoldViewer(context.Background()))
		if blk == nil || blk.Reason != awaitingReasonHostDispatch || blk.DispatchHold != nil || !blk.DecisionWithheld {
			t.Fatalf("awaiting = %+v", blk)
		}
		if q := f.au.queriedRuns(); len(q) != 0 {
			t.Fatalf("an unreadable caller read the audit chain of %v", q)
		}
	})
	t.Run("hold read error sets decision_unavailable", func(t *testing.T) {
		f := newAwaitingFixture(t)
		f.s.cfg.AuditRepo = holdErrAwaitingAudit{f.au}
		blk := f.s.campaignItemAwaitingForStatus(ctx, f.c, item(f.host), true, &campaignPendingAmendmentsPayload{}, nil, f.s.requestHoldViewer(context.Background()))
		if blk == nil || !blk.DecisionUnavailable || blk.DispatchHold != nil || blk.Reason != awaitingReasonHostDispatch {
			t.Fatalf("awaiting = %+v", blk)
		}
	})
}

// --- Host dispatcher heartbeat classification (#5489) ---

// hbAwaitingFixture is newAwaitingFixture with a heartbeat MemoryRepository
// wired and the server clock frozen at hdhNow.
func hbAwaitingFixture(t *testing.T) (*awaitingFixture, *dispatcherheartbeat.MemoryRepository) {
	t.Helper()
	f := newAwaitingFixture(t)
	mem := dispatcherheartbeat.NewMemoryRepository()
	f.s.cfg.HostDispatcherHeartbeatRepo = mem
	f.s.nowFunc = func() time.Time { return hdhNow }
	return f, mem
}

// seedPausedHeartbeat stores a fresh paused heartbeat for host under account.
func seedPausedHeartbeat(t *testing.T, repo dispatcherheartbeat.Repository, account, host string) {
	t.Helper()
	rec := hdhRec(host, 0, func(hb *hostdispatcher.Heartbeat) { hb.Paused = true })
	rec.AccountID = account
	if err := repo.Upsert(context.Background(), rec); err != nil {
		t.Fatalf("seed heartbeat: %v", err)
	}
}

// statusRawAwaiting returns issue_ref -> the raw awaiting key map.
func statusRawAwaiting(t *testing.T, w *httptest.ResponseRecorder) map[string]map[string]json.RawMessage {
	t.Helper()
	out := map[string]map[string]json.RawMessage{}
	for _, it := range statusItemsRaw(t, w) {
		var ref string
		_ = json.Unmarshal(it["issue_ref"], &ref)
		var blk map[string]json.RawMessage
		if raw, ok := it["awaiting"]; ok {
			if err := json.Unmarshal(raw, &blk); err != nil {
				t.Fatalf("decode awaiting: %v", err)
			}
		}
		out[ref] = blk
	}
	return out
}

func TestCampaignStatus_HostDispatcherHeartbeat_ThroughHandler(t *testing.T) {
	f, mem := hbAwaitingFixture(t)
	seedPausedHeartbeat(t, mem, "", "e2e-host")
	w := callCampaignStatusAs(f.s, f.c.ID, gateViewReadIdentity())
	got, _ := statusAwaitingByRef(t, w)
	host := got["issue:1"]
	if host == nil || host.Kind != awaitingKindHuman || host.Reason != awaitingReasonHostDispatchPaused ||
		host.NextStep != hdhText(awaitingReasonHostDispatchPaused, hostDispatcherStatePaused, "") ||
		host.HostDispatcher == nil || host.HostDispatcher.State != hostDispatcherStatePaused || host.HostDispatcher.Host != "e2e-host" {
		t.Fatalf("host item awaiting = %+v (host_dispatcher %+v)", host, host.HostDispatcher)
	}
	if manual := got["issue:2"]; manual == nil || manual.Reason != awaitingReasonOperatorDispatch || manual.HostDispatcher != nil {
		t.Fatalf("operator_dispatch item = %+v, want it untouched by the heartbeat", manual)
	}
	var hd map[string]json.RawMessage
	if err := json.Unmarshal(statusRawAwaiting(t, w)["issue:1"]["host_dispatcher"], &hd); err != nil {
		t.Fatalf("decode host_dispatcher: %v", err)
	}
	documented := map[string]bool{}
	for _, k := range hostDispatcherObservationKeys() {
		documented[k] = true
	}
	for k := range hd {
		if !documented[k] {
			t.Errorf("host_dispatcher key %q is not in the documented field list", k)
		}
	}
}

func TestCampaignStatus_HostDispatcherHeartbeat_UnreadableCallerUnchanged(t *testing.T) {
	f, mem := hbAwaitingFixture(t)
	seedPausedHeartbeat(t, mem, "", "e2e-host")
	w := callCampaignStatusAs(f.s, f.c.ID, Identity{Subject: "github:op", TokenID: "tok-x", Scopes: []string{"read:runs"}})
	raw := statusRawAwaiting(t, w)["issue:1"]
	if _, ok := raw["host_dispatcher"]; ok {
		t.Fatalf("unreadable caller got a host_dispatcher key: %v", raw)
	}
	got, _ := statusAwaitingByRef(t, w)
	if blk := got["issue:1"]; blk == nil || blk.Reason != awaitingReasonHostDispatch || !blk.DecisionWithheld {
		t.Fatalf("awaiting = %+v, want the unchanged host_dispatch block with decision_withheld", blk)
	}
	if n := mem.ListCalls(); n != 0 {
		t.Fatalf("ListCalls = %d for an unreadable caller, want 0", n)
	}
}

func TestCampaignStatus_HostDispatcherHeartbeat_UnwiredLegacy(t *testing.T) {
	f := newAwaitingFixture(t)
	w := callCampaignStatusAs(f.s, f.c.ID, gateViewReadIdentity())
	raw := statusRawAwaiting(t, w)["issue:1"]
	if _, ok := raw["host_dispatcher"]; ok {
		t.Fatalf("unwired store produced a host_dispatcher key: %v", raw)
	}
	got, _ := statusAwaitingByRef(t, w)
	if blk := got["issue:1"]; blk == nil || blk.Kind != awaitingKindHostDispatcher || blk.Reason != awaitingReasonHostDispatch || blk.DecisionUnavailable {
		t.Fatalf("awaiting = %+v, want the unchanged host_dispatch block without decision_unavailable", blk)
	}
}

func TestCampaignStatus_HostDispatcherHeartbeat_ReadErrorUnavailable(t *testing.T) {
	f, mem := hbAwaitingFixture(t)
	mem.ListErr = errors.New("heartbeats down")
	got, _ := statusAwaitingByRef(t, callCampaignStatusAs(f.s, f.c.ID, gateViewReadIdentity()))
	blk := got["issue:1"]
	if blk == nil || blk.Reason != awaitingReasonHostDispatch || !blk.DecisionUnavailable || blk.HostDispatcher != nil {
		t.Fatalf("awaiting = %+v, want the unchanged block with decision_unavailable", blk)
	}
	if gate := got["issue:3"]; gate == nil || gate.DecisionUnavailable {
		t.Fatalf("gate item = %+v: a heartbeat error must not mark a non-host_dispatcher block", gate)
	}
}

func TestCampaignStatus_HostDispatcherHeartbeat_ReadOncePerStatus(t *testing.T) {
	f, mem := hbAwaitingFixture(t)
	cr := f.s.cfg.CampaignRepo.(*holdCampaignRepo)
	mk := func(marked bool) *run.Run {
		r := seedPARun(f.rr.pendingAmendRunRepo, "acme/widgets", nil, nil)
		r.AutoDispatch, r.RunnerKind = marked, run.RunnerKindLocal
		f.rr.seedStage(r.ID, 1, run.StageStatePending)
		return r
	}
	a, b := mk(true), mk(true)
	two := cr.seedCampaignWithItems("acme/widgets", "issue:20", []*campaign.Item{
		{IssueRef: "issue:21", State: campaign.ItemStateRunning, RunID: idp(a.ID), Position: 0},
		{IssueRef: "issue:22", State: campaign.ItemStateRunning, RunID: idp(b.ID), Position: 1},
	})
	got, _ := statusAwaitingByRef(t, callCampaignStatusAs(f.s, two.ID, gateViewReadIdentity()))
	if got["issue:21"] == nil || got["issue:22"] == nil || got["issue:21"].Reason != awaitingReasonHostDispatcherAbsent ||
		got["issue:22"].Reason != awaitingReasonHostDispatcherAbsent {
		t.Fatalf("awaiting = %+v / %+v, want both heartbeat-classified absent", got["issue:21"], got["issue:22"])
	}
	if n := mem.ListCalls(); n != 1 {
		t.Fatalf("ListCalls = %d for two items sharing an account, want 1", n)
	}
	humanOnly := cr.seedCampaignWithItems("acme/widgets", "issue:30", []*campaign.Item{
		{IssueRef: "issue:31", State: campaign.ItemStateRunning, RunID: idp(mk(false).ID)},
	})
	callCampaignStatusAs(f.s, humanOnly.ID, gateViewReadIdentity())
	if n := mem.ListCalls(); n != 1 {
		t.Fatalf("ListCalls = %d after a campaign with no host_dispatcher item, want still 1", n)
	}
}

func TestCampaignItemAwaiting_DispatchHoldBeforeHeartbeat(t *testing.T) {
	f, mem := hbAwaitingFixture(t)
	seedPausedHeartbeat(t, mem, "", "e2e-host")
	f.au.seed(f.host.ID, 9, CategoryRunDispatchHoldSet, "")
	ctx := context.Background()
	it := &campaign.Item{IssueRef: "issue:1", State: campaign.ItemStateRunning, RunID: idp(f.host.ID)}
	blk := f.s.campaignItemAwaitingForStatus(ctx, f.c, it, true, nil, f.s.hostDispatcherHeartbeatLoaderForStatus(ctx), f.s.requestHoldViewer(context.Background()))
	if blk == nil || blk.Kind != awaitingKindHuman || blk.Reason != awaitingReasonDispatchHeld || blk.DispatchHold == nil || blk.HostDispatcher != nil {
		t.Fatalf("awaiting = %+v, want human/dispatch_held with no host_dispatcher", blk)
	}
	if n := mem.ListCalls(); n != 0 {
		t.Fatalf("ListCalls = %d for a held item, want 0", n)
	}
}

// TestCampaignStatus_HostDispatcherHeartbeat_AccountIsolation reads through
// the REAL Postgres heartbeat repository: an item run sees only untenanted
// heartbeats plus its own account's.
func TestCampaignStatus_HostDispatcherHeartbeat_AccountIsolation(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := dispatcherheartbeat.NewPostgresRepository(pool)
	f := newAwaitingFixture(t)
	f.s.cfg.HostDispatcherHeartbeatRepo = repo
	f.s.nowFunc = func() time.Time { return hdhNow }
	acctX := uuid.NewString()
	seedPausedHeartbeat(t, repo, acctX, "tenant-host")
	reason := func() string {
		t.Helper()
		got, _ := statusAwaitingByRef(t, callCampaignStatusAs(f.s, f.c.ID, gateViewReadIdentity()))
		if got["issue:1"] == nil {
			t.Fatal("issue:1 has no awaiting block")
		}
		return got["issue:1"].Reason
	}
	if r := reason(); r != awaitingReasonHostDispatcherAbsent {
		t.Fatalf("untenanted run with only an account-X heartbeat reads %q, want %q", r, awaitingReasonHostDispatcherAbsent)
	}
	f.host.AccountID = acctX
	if r := reason(); r != awaitingReasonHostDispatchPaused {
		t.Fatalf("account-X run with an account-X heartbeat reads %q, want %q", r, awaitingReasonHostDispatchPaused)
	}
	f.host.AccountID = ""
	seedPausedHeartbeat(t, repo, "", "shared-host")
	if r := reason(); r != awaitingReasonHostDispatchPaused {
		t.Fatalf("untenanted run with an untenanted heartbeat reads %q, want %q", r, awaitingReasonHostDispatchPaused)
	}
}

// TestCampaignStatus_UntilMergedNonOwnerPureProjection (#4762, approval
// condition 4): the awaiting block reads the item run's dispatch hold
// write-capable only for a campaignRefreshAccess caller. A read:audit caller
// from another account reads a SATISFIED until_merged hold through the pure
// projection (until_merged_satisfied, no clear row); the owner's read of the
// same fixture commits the release, so the no-write result is not vacuous.
func TestCampaignStatus_UntilMergedNonOwnerPureProjection(t *testing.T) {
	const owner = "acct-a"
	for _, tc := range []struct {
		name, acct string
		write      bool
	}{{"other account", "acct-b", false}, {"owner", owner, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAwaitingFixture(t)
			h := newHoldAudit()
			f.s.cfg.AuditRepo = h
			cr := f.s.cfg.CampaignRepo.(*holdCampaignRepo)
			cr.mu.Lock()
			cr.accounts[f.c.ID] = owner
			cr.mu.Unlock()
			target := seedPARun(f.rr.pendingAmendRunRepo, "acme/widgets", nil, nil)
			target.State = run.StateSucceeded
			h.untilMergedSeedPayload(t, f.host.ID, CategoryRunDispatchHoldSet, runDispatchHoldAuditPayload{
				Action: "set", Reason: "wait", Actor: "github:op",
				UntilMerged: []untilMergedTarget{{Ref: target.ID.String(), RunID: target.ID.String()}},
			})
			h.untilMergedSeedPayload(t, target.ID, CategoryPRMerged, map[string]any{"pr_url": "u"})
			id := gateViewReadIdentity()
			id.AccountID = tc.acct
			got, _ := statusAwaitingByRef(t, callCampaignStatusAs(f.s, f.c.ID, id))
			blk := got["issue:1"]
			cleared := len(h.untilMergedRowsOf(f.host.ID, CategoryRunDispatchHoldCleared))
			if tc.write {
				if cleared != 1 || blk == nil || blk.DispatchHold != nil {
					t.Fatalf("owner read: cleared rows = %d, awaiting = %+v; want the release committed", cleared, blk)
				}
				return
			}
			if cleared != 0 || blk == nil || blk.DispatchHold == nil || !blk.DispatchHold.UntilMergedSatisfied {
				t.Fatalf("other-account read: cleared rows = %d, awaiting = %+v; want the pure projection, nothing written", cleared, blk)
			}
		})
	}
}

// --- The classified stage's concurrency block (ADR-154 D3 / #5745) ---

// awaitingConcStore answers StatusForStages with a queued, provenance-bearing
// block for EVERY requested stage (unless none or err is set), so in the
// tests below only the awaiting gates decide whether the block is attached.
// It records every requested stage id.
type awaitingConcStore struct {
	concurrency.Store
	mu    sync.Mutex
	err   error
	none  bool
	asked []uuid.UUID
}

func (c *awaitingConcStore) StatusForStages(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]concurrency.Status, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked = append(c.asked, ids...)
	if c.err != nil {
		return nil, c.err
	}
	out := map[uuid.UUID]concurrency.Status{}
	if c.none {
		return out, nil
	}
	for _, id := range ids {
		out[id] = awaitingConcStatus()
	}
	return out, nil
}

func (c *awaitingConcStore) askedIDs() []uuid.UUID {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]uuid.UUID(nil), c.asked...)
}

// awaitingConcStatus is a queued two-group set: the capacity group under the
// fishhawkd default, and local-implement:h1 under the fishhawkd default
// beside a stale declaration of 3.
func awaitingConcStatus() concurrency.Status {
	return concurrency.Status{
		State: concurrency.SlotQueued, GroupKey: "local-implement:h1", Limit: 2, Position: 1,
		Holders: []concurrency.Holder{}, EnqueuedAt: hdhNow, WaiterLive: true,
		Groups: []concurrency.GroupState{
			{Key: "host:h1:capacity", Scope: concurrency.ScopeHost, Limit: 3, Position: 1, Holders: []concurrency.Holder{},
				Provenance: concurrency.LimitProvenance{Source: concurrency.LimitSourceFishhawkdDefault}},
			{Key: "local-implement:h1", Scope: concurrency.ScopeHost, Limit: 2, Position: 1, Holders: []concurrency.Holder{},
				Provenance: concurrency.LimitProvenance{Source: concurrency.LimitSourceFishhawkdDefault,
					IgnoredDeclaration: concurrency.IgnoredDeclarationStale, IgnoredDeclarationLimit: 3}},
		},
	}
}

// assertAwaitingConcurrencyBlock checks blk carries awaitingConcStatus's
// projection, provenance included.
func assertAwaitingConcurrencyBlock(t *testing.T, blk *campaignItemAwaitingPayload) {
	t.Helper()
	if blk == nil || blk.Concurrency == nil {
		t.Fatalf("awaiting = %+v, want a concurrency block", blk)
	}
	c := blk.Concurrency
	if c.Status != stageConcurrencyStatusQueued || c.Group != "local-implement:h1" || c.Limit != 2 || len(c.Groups) != 2 {
		t.Fatalf("concurrency = %+v, want the queued local-implement:h1 block with two groups", c)
	}
	capG, impl := c.Groups[0], c.Groups[1]
	if capG.Group != "host:h1:capacity" || capG.Source != concurrency.LimitSourceFishhawkdDefault || capG.IgnoredDeclaration != nil {
		t.Fatalf("capacity group = %+v, want source fishhawkd_default and no ignored_declaration", capG)
	}
	if impl.Group != "local-implement:h1" || impl.Source != concurrency.LimitSourceFishhawkdDefault || impl.IgnoredDeclaration == nil ||
		impl.IgnoredDeclaration.Reason != concurrency.IgnoredDeclarationStale || impl.IgnoredDeclaration.Limit != 3 {
		t.Fatalf("implement group = %+v (ignored %+v), want fishhawkd_default beside a stale declaration of 3", impl, impl.IgnoredDeclaration)
	}
}

// TestCampaignItemAwaiting_ConcurrencyBlock: the awaiting block carries the
// classified stage's concurrency block, recorded provenance included, only
// for a READABLE caller on the STATUS read while the stage is pending or
// awaiting_host_dispatch. The fake store answers a block for every stage it
// is asked about, so each absent case is decided by a gate, not by the
// store.
func TestCampaignItemAwaiting_ConcurrencyBlock(t *testing.T) {
	ctx := context.Background()
	item := func(r *run.Run) *campaign.Item {
		return &campaign.Item{IssueRef: "issue:x", State: campaign.ItemStateRunning, RunID: idp(r.ID)}
	}
	withStore := func(t *testing.T) (*awaitingFixture, *awaitingConcStore) {
		t.Helper()
		f := newAwaitingFixture(t)
		cs := &awaitingConcStore{}
		f.s.cfg.Concurrency = cs
		return f, cs
	}
	mk := func(f *awaitingFixture, state run.StageState) (*run.Run, *run.Stage) {
		r := seedPARun(f.rr.pendingAmendRunRepo, "acme/widgets", nil, nil)
		r.AutoDispatch, r.RunnerKind = true, run.RunnerKindLocal
		st := f.rr.seedStage(r.ID, 1, state)
		st.Type = run.StageTypeImplement
		return r, st
	}

	t.Run("readable status read carries the recorded provenance on the wire", func(t *testing.T) {
		f, cs := withStore(t)
		w := callCampaignStatusAs(f.s, f.c.ID, gateViewReadIdentity())
		got, keys := statusAwaitingByRef(t, w)
		assertAwaitingConcurrencyBlock(t, got["issue:1"])
		if host := got["issue:1"]; host.Kind != awaitingKindHostDispatcher || host.Reason != awaitingReasonHostDispatch {
			t.Fatalf("host item = %s/%s, want the classification unchanged", host.Kind, host.Reason)
		}
		if gate := got["issue:3"]; gate == nil || gate.Concurrency != nil || slices.Contains(keys["issue:3"], "concurrency") {
			t.Fatalf("awaiting_approval item = %+v (keys %v), want no concurrency key", gate, keys["issue:3"])
		}
		raw := statusRawAwaiting(t, w)["issue:1"]
		var wire struct {
			Groups []map[string]json.RawMessage `json:"groups"`
		}
		if err := json.Unmarshal(raw["concurrency"], &wire); err != nil || len(wire.Groups) != 2 {
			t.Fatalf("decode concurrency: %v (%s)", err, raw["concurrency"])
		}
		if string(wire.Groups[1]["source"]) != `"fishhawkd_default"` ||
			string(wire.Groups[1]["ignored_declaration"]) != `{"reason":"stale","limit":3}` {
			t.Fatalf("implement group wire = %v, want source + ignored_declaration", wire.Groups[1])
		}
		// The store is asked only about the item runs' own pending stages.
		own := map[uuid.UUID]bool{}
		for _, r := range []*run.Run{f.host, f.manual} {
			stages, _ := f.rr.ListStagesForRun(ctx, r.ID)
			own[stages[0].ID] = true
		}
		asked := cs.askedIDs()
		if len(asked) != 2 {
			t.Fatalf("StatusForStages asked %v, want the two pending item stages", asked)
		}
		for _, id := range asked {
			if !own[id] {
				t.Fatalf("StatusForStages asked about %s, not a pending item stage", id)
			}
		}
	})
	t.Run("awaiting_host_dispatch stage carries the block", func(t *testing.T) {
		f, _ := withStore(t)
		r, _ := mk(f, run.StageStateAwaitingHostDispatch)
		assertAwaitingConcurrencyBlock(t, f.s.campaignItemAwaitingForStatus(ctx, f.c, item(r), true, nil, nil, f.s.requestHoldViewer(context.Background())))
	})
	t.Run("unreadable caller gets no block and no read", func(t *testing.T) {
		f, cs := withStore(t)
		w := callCampaignStatusAs(f.s, f.c.ID, Identity{Subject: "github:op", TokenID: "tok-x", Scopes: []string{"read:runs"}})
		for ref, raw := range statusRawAwaiting(t, w) {
			if _, ok := raw["concurrency"]; ok {
				t.Fatalf("%s: unreadable caller got a concurrency key: %s", ref, raw["concurrency"])
			}
		}
		if blk := f.s.campaignItemAwaitingForStatus(ctx, f.c, item(f.host), false, nil, nil, f.s.requestHoldViewer(context.Background())); blk == nil || blk.Concurrency != nil || !blk.DecisionWithheld {
			t.Fatalf("unreadable awaiting = %+v, want decision_withheld and no concurrency", blk)
		}
		if asked := cs.askedIDs(); len(asked) != 0 {
			t.Fatalf("StatusForStages asked %v for an unreadable caller, want no read", asked)
		}
	})
	t.Run("watch projection never attaches the block", func(t *testing.T) {
		f, cs := withStore(t)
		blk := f.s.campaignItemAwaitingProjected(ctx, f.c, item(f.host), true, nil, nil, f.s.requestHoldViewer(context.Background()))
		if blk == nil || blk.Reason != awaitingReasonHostDispatch || blk.Concurrency != nil {
			t.Fatalf("projected awaiting = %+v, want the host_dispatch block with no concurrency", blk)
		}
		if asked := cs.askedIDs(); len(asked) != 0 {
			t.Fatalf("StatusForStages asked %v on the watch projection, want no read", asked)
		}
	})
	t.Run("store read error omits the field and keeps the block", func(t *testing.T) {
		f, cs := withStore(t)
		cs.err = errors.New("slots down")
		blk := f.s.campaignItemAwaitingForStatus(ctx, f.c, item(f.host), true, nil, nil, f.s.requestHoldViewer(context.Background()))
		if blk == nil || blk.Concurrency != nil || blk.Kind != awaitingKindHostDispatcher || blk.Reason != awaitingReasonHostDispatch || blk.StageID == "" {
			t.Fatalf("awaiting = %+v, want the unchanged host_dispatch block with no concurrency", blk)
		}
		if len(cs.askedIDs()) != 1 {
			t.Fatalf("StatusForStages asked %v, want one read (the error path must be reached)", cs.askedIDs())
		}
	})
	t.Run("no active slot row omits the field", func(t *testing.T) {
		f, cs := withStore(t)
		cs.none = true
		if blk := f.s.campaignItemAwaitingForStatus(ctx, f.c, item(f.host), true, nil, nil, f.s.requestHoldViewer(context.Background())); blk == nil || blk.Concurrency != nil {
			t.Fatalf("awaiting = %+v, want no concurrency without an active slot row", blk)
		}
	})
	t.Run("no slot store wired omits the field", func(t *testing.T) {
		f := newAwaitingFixture(t)
		if blk := f.s.campaignItemAwaitingForStatus(ctx, f.c, item(f.host), true, nil, nil, f.s.requestHoldViewer(context.Background())); blk == nil || blk.Concurrency != nil {
			t.Fatalf("awaiting = %+v, want no concurrency with no slot store", blk)
		}
	})
	t.Run("in_flight stage gets no block and no read", func(t *testing.T) {
		f, cs := withStore(t)
		r, _ := mk(f, run.StageStateRunning)
		blk := f.s.campaignItemAwaitingForStatus(ctx, f.c, item(r), true, nil, nil, f.s.requestHoldViewer(context.Background()))
		if blk == nil || blk.Reason != awaitingReasonInFlight || blk.Concurrency != nil {
			t.Fatalf("awaiting = %+v, want in_flight with no concurrency", blk)
		}
		if asked := cs.askedIDs(); len(asked) != 0 {
			t.Fatalf("StatusForStages asked %v for an in-flight stage, want no read", asked)
		}
	})
	t.Run("unparseable stage id reads no block", func(t *testing.T) {
		f, cs := withStore(t)
		blk := campaignItemAwaitingPayload{StageID: "not-a-uuid", StageState: string(run.StageStatePending)}
		if got := f.s.awaitingStageConcurrency(ctx, blk); got != nil {
			t.Fatalf("awaitingStageConcurrency = %+v for an unparseable stage id, want nil", got)
		}
		if asked := cs.askedIDs(); len(asked) != 0 {
			t.Fatalf("StatusForStages asked %v for an unparseable stage id, want no read", asked)
		}
	})
}

// --- Dispatch-hold projection redaction (E116.46 / #6198) ---

const (
	cadrAcctA   = "00000000-0000-0000-0000-00000000ca01"
	cadrAcctB   = "00000000-0000-0000-0000-00000000cb02"
	cadrMarker  = "cadr-redact-marker-0e7d22"
	cadrHolder  = "github:hidden-holder"
	cadrHidden  = "acme/hidden"
	cadrVisible = "acme/widgets"
)

// seedCadrParentHold seeds, BY CONSTRUCTION, a run_dispatch_hold_set row on
// runID carrying the reason marker and the hidden holder.
func seedCadrParentHold(t *testing.T, a *awaitingAuditFake, runID uuid.UUID) {
	t.Helper()
	body, err := json.Marshal(runDispatchHoldAuditPayload{Action: runDispatchHoldActionSet, Reason: cadrMarker, Actor: cadrHolder})
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.rows[runID] = append(a.rows[runID], &audit.Entry{Sequence: 9, Category: CategoryRunDispatchHoldSet,
		Timestamp: time.Unix(1_700_000_100, 0).UTC(), Payload: body})
	a.mu.Unlock()
}

// cadrWorld seeds parent P (parentAcct, parentRepo) held with the marker, a
// host-dispatch child H (marked local, plan pending) and a gate child G (plan
// awaiting_approval), both DecomposedFrom P in account A, and a campaign in
// acme/widgets whose running items link them.
func cadrWorld(t *testing.T, f *awaitingFixture, parentAcct, parentRepo string) (p, h, g *run.Run, c *campaign.Campaign) {
	t.Helper()
	p = seedPARun(f.rr.pendingAmendRunRepo, parentRepo, nil, nil)
	p.AccountID = parentAcct
	seedCadrParentHold(t, f.au, p.ID)
	mk := func(state run.StageState) *run.Run {
		r := seedPARun(f.rr.pendingAmendRunRepo, cadrVisible, &p.ID, nil)
		r.AccountID = cadrAcctA
		r.AutoDispatch, r.RunnerKind = true, run.RunnerKindLocal
		f.rr.seedStage(r.ID, 1, state)
		return r
	}
	h, g = mk(run.StageStatePending), mk(run.StageStateAwaitingApproval)
	c = f.s.cfg.CampaignRepo.(*holdCampaignRepo).seedCampaignWithItems(cadrVisible, "issue:80", []*campaign.Item{
		{IssueRef: "issue:81", State: campaign.ItemStateRunning, RunID: idp(h.ID), Position: 0},
		{IssueRef: "issue:82", State: campaign.ItemStateRunning, RunID: idp(g.ID), Position: 1},
	})
	return p, h, g, c
}

// cadrRawAwaiting returns issue_ref -> the item's raw awaiting object.
func cadrRawAwaiting(t *testing.T, w *httptest.ResponseRecorder) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, it := range statusItemsRaw(t, w) {
		var ref string
		_ = json.Unmarshal(it["issue_ref"], &ref)
		var blk map[string]any
		if raw, ok := it["awaiting"]; ok {
			if err := json.Unmarshal(raw, &blk); err != nil {
				t.Fatalf("decode awaiting: %v", err)
			}
		}
		out[ref] = blk
	}
	return out
}

// cadrRedacted reports whether v is exactly {held: true, inherited: true}.
func cadrRedacted(v any) bool {
	h, _ := v.(map[string]any)
	return len(h) == 2 && h["held"] == true && h["inherited"] == true
}

// TestCampaignAwaitingDispatchHoldRedaction_ForStatus: the campaign status
// read renders a hidden parent's inherited hold redacted. The host item reads
// dispatch_held with the inherited next_step; the gate item keeps
// gate_approval with the redacted hold attached (approval condition 4). A
// parent in the caller's own account renders in full with today's text.
func TestCampaignAwaitingDispatchHoldRedaction_ForStatus(t *testing.T) {
	caller := gateViewReadIdentity()
	caller.AccountID = cadrAcctA
	t.Run("hidden parent redacts", func(t *testing.T) {
		f := newAwaitingFixture(t)
		p, _, _, c := cadrWorld(t, f, cadrAcctB, cadrVisible)
		w := callCampaignStatusAs(f.s, c.ID, caller)
		got := cadrRawAwaiting(t, w)
		host, gate := got["issue:81"], got["issue:82"]
		if host == nil || !cadrRedacted(host["dispatch_hold"]) || host["reason"] != awaitingReasonDispatchHeld ||
			host["next_step"] != awaitingNextStepDispatchHeldInherited {
			t.Fatalf("host awaiting = %v; want the redacted hold, dispatch_held and the inherited next_step", host)
		}
		if gate == nil || !cadrRedacted(gate["dispatch_hold"]) || gate["reason"] != awaitingReasonGateApproval ||
			gate["next_step"] != awaitingNextSteps[awaitingReasonGateApproval] {
			t.Fatalf("gate awaiting = %v; want gate_approval kept with the redacted hold attached", gate)
		}
		body := w.Body.String()
		if strings.Contains(body, cadrMarker) || strings.Contains(body, cadrHolder) || strings.Contains(body, p.ID.String()) {
			t.Fatalf("status body names the hidden parent, its reason or holder:\n%s", body)
		}
	})
	t.Run("visible parent renders in full", func(t *testing.T) {
		f := newAwaitingFixture(t)
		p, _, _, c := cadrWorld(t, f, cadrAcctA, cadrVisible)
		got := cadrRawAwaiting(t, callCampaignStatusAs(f.s, c.ID, caller))
		host := got["issue:81"]
		h, _ := host["dispatch_hold"].(map[string]any)
		if h["held_run_id"] != p.ID.String() || h["reason"] != cadrMarker || h["held_by"] != cadrHolder ||
			host["next_step"] != awaitingNextSteps[awaitingReasonDispatchHeld] {
			t.Fatalf("host awaiting = %v; want P's full hold and today's next_step", host)
		}
	})
}

// TestCampaignStatus_HoldViewerOncePerRequest (approval condition 6): the
// status read builds ONE dispatch-hold viewer per request, outside the item
// loop. A cookie session (repository filter applies) reads a campaign whose
// three items all inherit the hold of an untenanted parent in a repository
// the caller cannot read: every block is redacted, and the counting
// visibility provider sees exactly one resolution of the parent's repository
// (the repoFilter memo is per viewer, so a viewer per item would ask three
// times). A second request resolves once more.
func TestCampaignStatus_HoldViewerOncePerRequest(t *testing.T) {
	f := newAwaitingFixture(t)
	vis := newFakeRepoVisibility(map[string]bool{cadrVisible: true})
	f.s.cfg.RepoVisibility = vis
	p := seedPARun(f.rr.pendingAmendRunRepo, cadrHidden, nil, nil)
	seedCadrParentHold(t, f.au, p.ID)
	items := make([]*campaign.Item, 0, 3)
	for i := 0; i < 3; i++ {
		r := seedPARun(f.rr.pendingAmendRunRepo, cadrVisible, &p.ID, nil)
		r.AutoDispatch, r.RunnerKind = true, run.RunnerKindLocal
		f.rr.seedStage(r.ID, 1, run.StageStatePending)
		items = append(items, &campaign.Item{IssueRef: fmt.Sprintf("issue:9%d", i), State: campaign.ItemStateRunning, RunID: idp(r.ID), Position: i})
	}
	c := f.s.cfg.CampaignRepo.(*holdCampaignRepo).seedCampaignWithItems(cadrVisible, "issue:90", items)
	cookie := Identity{Subject: "github:alice", UserID: "00000000-0000-0000-0000-0000000000a1",
		SessionID: "00000000-0000-0000-0000-0000000000a2"}
	hiddenCalls := func() int {
		vis.mu.Lock()
		defer vis.mu.Unlock()
		n := 0
		for _, call := range vis.calls {
			if strings.HasSuffix(call, "|"+cadrHidden) {
				n++
			}
		}
		return n
	}
	for req := 1; req <= 2; req++ {
		got := cadrRawAwaiting(t, callCampaignStatusAs(f.s, c.ID, cookie))
		for _, it := range items {
			if blk := got[it.IssueRef]; blk == nil || !cadrRedacted(blk["dispatch_hold"]) {
				t.Fatalf("request %d item %s awaiting = %v; want the redacted hold", req, it.IssueRef, blk)
			}
		}
		if n := hiddenCalls(); n != req {
			t.Fatalf("after request %d the hidden repository was resolved %d time(s); want exactly one per request", req, n)
		}
	}
}
