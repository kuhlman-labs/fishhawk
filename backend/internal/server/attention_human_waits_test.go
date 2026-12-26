package server

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

// attnRawItems decodes the items as raw objects, so a test can tell an absent
// key from a zero value.
func attnRawItems(t *testing.T, rec *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return body.Items
}

// TestAttention_DeployApproval_Listed (#6518): a run parked at its deploy gate
// was missing from the queue.
func TestAttention_DeployApproval_Listed(t *testing.T) {
	f := newAttnFixture()
	f.runs.seed(attnID(1), "acme/app", run.StateRunning, attnT0, "Ship it")
	f.runs.addStage(attnID(1), attnID(2), run.StageTypeDeploy, run.StageStateAwaitingDeployApproval, attnT0)
	got := decodeAttention(t, getAttention(t, New(f.config()), attnReader(""), ""))
	if len(got.Items) != 1 || got.Items[0].Kind != attentionKindDeployApproval || got.Items[0].StageID != attnID(2).String() {
		t.Fatalf("items = %+v, want one deploy_approval on the parked stage", got.Items)
	}
}

// TestAttention_ReviewGate_ListedWithoutConcerns (#6518): a parked implement
// or review gate with no open concern was missing from the queue.
func TestAttention_ReviewGate_ListedWithoutConcerns(t *testing.T) {
	for _, typ := range []run.StageType{run.StageTypeImplement, run.StageTypeReview} {
		t.Run(string(typ), func(t *testing.T) {
			f := newAttnFixture()
			f.runs.seed(attnID(1), "acme/app", run.StateRunning, attnT0, "Review it")
			f.runs.addStage(attnID(1), attnID(2), typ, run.StageStateAwaitingApproval, attnT0)
			got := decodeAttention(t, getAttention(t, New(f.config()), attnReader(""), ""))
			if len(got.Items) != 1 || got.Items[0].Kind != attentionKindReviewGate || got.Items[0].StageID != attnID(2).String() {
				t.Fatalf("items = %+v degraded = %+v, want one review_gate on the parked stage", got.Items, got.Degraded)
			}
		})
	}
}

// TestAttention_ScanLimitKeepsOldest (#6518): past the scan limit the runs
// left out must be the NEWEST, in each scanned state.
func TestAttention_ScanLimitKeepsOldest(t *testing.T) {
	f := newAttnFixture()
	const extra = 5
	for i := 0; i < attentionRunScanLimit+extra; i++ {
		f.seedPlanGateRun(attnID(2000+2*i), attnID(2001+2*i), "acme/app", run.StatePending, attnT0.Add(time.Duration(i)*time.Minute))
	}
	got := decodeAttention(t, getAttention(t, New(f.config()), attnReader(""), "?limit=500"))
	if !got.Truncated || len(got.Items) != attentionRunScanLimit {
		t.Fatalf("items = %d truncated = %v, want %d + truncated", len(got.Items), got.Truncated, attentionRunScanLimit)
	}
	listed := map[string]bool{}
	for _, it := range got.Items {
		listed[it.RunID] = true
	}
	for i := 0; i < attentionRunScanLimit; i++ {
		if id := attnID(2000 + 2*i).String(); !listed[id] {
			t.Fatalf("run %d of %d (oldest first) was dropped by the scan limit; the newest must be", i, attentionRunScanLimit+extra)
		}
	}
}

// attnGateSpec declares two implement reviewers and a pull-request review gate.
const attnGateSpec = `version: "2"
workflows:
  feature_change:
    stages:
      - id: implement
        type: implement
        executor: {agent: claude-code}
        reviewers: {agents: [{provider: claudecode}, {provider: codex}]}
      - id: review
        type: review
        executor: {human: true}
        inputs:
          - {artifact: pull_request, from_stage: implement}
`

const attnGateSpecAcceptance = attnGateSpec + `      - id: accept
        type: acceptance
        executor: {agent: claude-code}
        egress:
          target_hosts: ["staging.example.com:8443"]
`

// attnGate is a run delivered to its review gate with both agent reviews in.
type attnGate struct {
	*attnFixture
	cfg       Config
	run       *run.Run
	implement *run.Stage
	gate      *run.Stage
}

func (g *attnGate) entry(seq int64, category string, payload map[string]any) {
	raw, _ := json.Marshal(payload)
	g.audit.seeded = append(g.audit.seeded, &audit.Entry{ID: uuid.New(), Sequence: seq, RunID: &g.run.ID,
		StageID: &g.implement.ID, Timestamp: attnT0, Category: category, Payload: raw})
}

func (g *attnGate) round(started int64, verdicts int) {
	g.entry(started, "implement_review_started", map[string]any{"configured_agents": 2})
	for i := range verdicts {
		g.entry(started+1+int64(i), "implement_reviewed", map[string]any{"verdict": "approve"})
	}
}

// failedRound is a settled round in which no reviewer gave a verdict.
func (g *attnGate) failedRound(started int64) {
	g.entry(started, "implement_review_started", map[string]any{"configured_agents": 2})
	g.entry(started+1, "implement_review_failed", map[string]any{"reason": "timeout"})
	g.entry(started+2, "implement_review_failed", map[string]any{"reason": "timeout"})
}

// slice adds a succeeded decomposed child. started 0 records no review round;
// otherwise the round has one configured reviewer and the given outcomes.
func (g *attnGate) slice(n int, started int64, outcomes ...string) {
	child := g.runs.seed(attnID(100+n), "acme/app", run.StateSucceeded, attnT0, "Slice")
	child.DecomposedFrom, child.SliceIndex = &g.run.ID, &n
	if started == 0 {
		return
	}
	for i, category := range append([]string{"implement_review_started"}, outcomes...) {
		raw, _ := json.Marshal(map[string]any{"configured_agents": 1, "verdict": "approve"})
		g.audit.seeded = append(g.audit.seeded, &audit.Entry{ID: uuid.New(), Sequence: started + int64(i),
			RunID: &child.ID, Timestamp: attnT0, Category: category, Payload: raw})
	}
}

func (g *attnGate) fixup(trigger int64, settled string) {
	g.entry(trigger, CategoryStageFixupTriggered, map[string]any{"stage_id": g.implement.ID, "concern_ids": []string{}})
	if settled != "" {
		g.entry(trigger+1, settled, map[string]any{})
	}
}

func (g *attnGate) queue(edit func(*mergequeue.Entry)) {
	g.cfg.MergeQueue = &mcqFaultStore{activeForRun: func(id uuid.UUID) (mergequeue.Status, bool, error) {
		st := mcqHeldStatus(id, 1, nil, "h")
		edit(&st.Entry)
		return st, true, nil
	}}
}

func newAttnGate() *attnGate {
	f := newAttnFixture()
	g := &attnGate{attnFixture: f, cfg: f.config()}
	g.cfg.PlanReviewer = &fakePlanReviewer{}
	g.run = f.runs.seed(attnID(1), "acme/app", run.StateRunning, attnT0, "Review it")
	g.run.WorkflowSpec = []byte(attnGateSpec)
	g.implement = f.runs.addStage(g.run.ID, attnID(2), run.StageTypeImplement, run.StageStateSucceeded, attnT0)
	g.gate = f.runs.addStage(g.run.ID, attnID(3), run.StageTypeReview, run.StageStateAwaitingApproval, attnT0)
	return g
}

// TestAttention_ReviewGate_OnlyWhenAPersonIsNext walks every leg of
// reviewGateNext from one baseline in which a person IS next, so each case
// proves its own leg: "person" lists the item, "system" says nothing at all,
// "undetermined" lists nothing and degrades.
func TestAttention_ReviewGate_OnlyWhenAPersonIsNext(t *testing.T) {
	const person, system, undetermined = "person", "system", "undetermined"
	now := attnT0
	for _, tc := range []struct {
		name string
		edit func(g *attnGate)
		want string
	}{
		{"both reviews in", func(g *attnGate) { g.round(10, 2) }, person},
		{"a reviewer still working", func(g *attnGate) { g.round(10, 1) }, system},
		{"a newer round in flight", func(g *attnGate) { g.round(10, 2); g.round(20, 0) }, system},
		{"no round recorded", func(*attnGate) {}, undetermined},
		{"no reviewer backend wired", func(g *attnGate) { g.cfg.PlanReviewer = nil }, person},
		{"rounds unreadable", func(g *attnGate) {
			g.round(10, 2)
			g.audit.listByCategoryErrCategory = "implement_reviewed"
		}, undetermined},
		{"no audit store", func(g *attnGate) { g.cfg.AuditRepo = nil }, undetermined},
		{"unparseable workflow spec", func(g *attnGate) { g.round(10, 2); g.run.WorkflowSpec = []byte("{") }, undetermined},

		{"implement stage re-opened", func(g *attnGate) { g.round(10, 2); g.implement.State = run.StageStatePending }, system},
		{"implement stage running", func(g *attnGate) { g.round(10, 2); g.implement.State = run.StageStateRunning }, system},
		{"implement stage failed", func(g *attnGate) { g.round(10, 2); g.implement.State = run.StageStateFailed }, system},

		{"fix-up routed, no outcome yet", func(g *attnGate) { g.round(10, 2); g.fixup(20, "") }, undetermined},
		{"fix-up changed nothing", func(g *attnGate) { g.round(10, 2); g.fixup(20, CategoryFixupNoChanges) }, person},
		{"fix-up pushed, not re-reviewed", func(g *attnGate) { g.round(10, 2); g.fixup(20, CategoryFixupPushed) }, undetermined},
		{"fix-up pushed and re-reviewed", func(g *attnGate) {
			g.round(10, 2)
			g.fixup(20, CategoryFixupPushed)
			g.round(30, 2)
		}, person},
		{"fix-up history unreadable", func(g *attnGate) {
			g.round(10, 2)
			g.audit.listByCategoryErrCategory = CategoryStageFixupTriggered
		}, undetermined},

		{"acceptance not run yet", func(g *attnGate) {
			g.round(10, 2)
			g.run.WorkflowSpec = []byte(attnGateSpecAcceptance)
			g.runs.addStage(g.run.ID, attnID(4), run.StageTypeAcceptance, run.StageStatePending, attnT0)
		}, system},
		{"acceptance passed", func(g *attnGate) {
			g.round(10, 2)
			g.run.WorkflowSpec = []byte(attnGateSpecAcceptance)
			g.runs.addStage(g.run.ID, attnID(4), run.StageTypeAcceptance, run.StageStateSucceeded, attnT0)
			g.entry(40, CategoryAcceptanceOutcomeRecorded, map[string]any{"verdict": "passed"})
		}, person},
		{"an implement gate does not wait on acceptance", func(g *attnGate) {
			g.round(10, 2)
			g.run.WorkflowSpec = []byte(attnGateSpecAcceptance)
			g.implement.State, g.gate.State = run.StageStateAwaitingApproval, run.StageStatePending
			g.gate = g.implement
		}, person},

		{"parent round failed, slice never reviewed", func(g *attnGate) { g.failedRound(20); g.slice(0, 0) }, undetermined},
		{"parent round failed, slice round failed", func(g *attnGate) {
			g.failedRound(20)
			g.slice(0, 10, "implement_review_failed")
		}, undetermined},
		{"parent round failed, slice review running", func(g *attnGate) { g.failedRound(20); g.slice(0, 10) }, system},
		{"parent round failed, one slice running and one never reviewed", func(g *attnGate) {
			g.failedRound(20)
			g.slice(0, 10)
			g.slice(1, 0)
		}, undetermined},
		{"parent round failed, every slice reviewed", func(g *attnGate) {
			g.failedRound(20)
			g.slice(0, 10, "implement_reviewed")
		}, person},

		{"queued to merge", func(g *attnGate) {
			g.round(10, 2)
			g.queue(func(e *mergequeue.Entry) { e.MergeIntentAt = &now })
		}, system},
		{"queue waits for the approval", func(g *attnGate) {
			g.round(10, 2)
			g.queue(func(e *mergequeue.Entry) { e.MergeIntentAt = &now; e.ApprovalWaitOpen = true })
		}, person},
		{"queue yielded for the approval", func(g *attnGate) {
			g.round(10, 2)
			g.queue(func(e *mergequeue.Entry) {
				e.MergeIntentAt, e.YieldedAt = &now, &now
				e.YieldReason = mergeCandidateQueueReasonForgeApprovalReviewRequired
			})
		}, person},
		{"queue yielded on pending checks", func(g *attnGate) {
			g.round(10, 2)
			g.queue(func(e *mergequeue.Entry) {
				e.MergeIntentAt, e.YieldedAt, e.YieldReason = &now, &now, mergeQueueYieldMergeChecksPending
			})
		}, system},
		{"candidate passed with no merge decision", func(g *attnGate) {
			g.round(10, 2)
			g.queue(func(e *mergequeue.Entry) { e.Phase = mergequeue.PhasePassed })
		}, person},
		{"queue unreadable", func(g *attnGate) {
			g.round(10, 2)
			g.cfg.MergeQueue = &mcqFaultStore{activeForRun: func(uuid.UUID) (mergequeue.Status, bool, error) {
				return mergequeue.Status{}, false, errMCQStore
			}}
		}, undetermined},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newAttnGate()
			tc.edit(g)
			got := decodeAttention(t, getAttention(t, New(g.cfg), attnReader(""), ""))
			outcome := system
			switch {
			case slices.Contains(attnKinds(got.Items), attentionKindReviewGate):
				outcome = person
				if it := got.Items[0]; it.StageID != g.gate.ID.String() || it.Context.StageKind != string(g.gate.Type) {
					t.Errorf("item = %+v, want the parked %s stage %s", it, g.gate.Type, g.gate.ID)
				}
			case attnHasDegraded(got, attentionDegradedReviewGateUndetermined, g.run.ID.String()):
				outcome = undetermined
			}
			if outcome != tc.want {
				t.Errorf("next = %s, want %s; items %+v degraded %+v", outcome, tc.want, got.Items, got.Degraded)
			}
			if tc.want == system && len(got.Degraded) != 0 {
				t.Errorf("degraded = %+v, want a complete page", got.Degraded)
			}
		})
	}
}

// TestAttention_ReviewGate_AnsweredOn pins answered_on to what POST
// /v0/stages/{id}/approvals does with the same stage: "github" exactly where
// it refuses with review_stage_managed_by_github.
func TestAttention_ReviewGate_AnsweredOn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		workflow string
		spec     string
		typ      run.StageType
		executor run.ExecutorKind
		want     string
	}{
		{"pull-request review gate", "feature_change", featureChangeReviewSpec, run.StageTypeReview, run.ExecutorHuman, "github"},
		{"human review gate without a pull request", "backlog_grooming", groomingReviewSpec, run.StageTypeReview, run.ExecutorHuman, "fishhawk"},
		{"agent-executor review row", "backlog_grooming", groomingReviewSpec, run.StageTypeReview, run.ExecutorAgent, "github"},
		{"implement gate", "feature_change", featureChangeReviewSpec, run.StageTypeImplement, run.ExecutorAgent, "fishhawk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAttnFixture()
			ru := f.runs.seed(attnID(1), "acme/app", run.StateRunning, attnT0, "Gate")
			ru.WorkflowID, ru.WorkflowSpec = tc.workflow, []byte(tc.spec)
			st := f.runs.addStage(ru.ID, attnID(2), tc.typ, run.StageStateAwaitingApproval, attnT0)
			st.ExecutorKind = tc.executor
			cfg := f.config()
			approvals := newFakeApprovalRepo()
			cfg.ApprovalRepo = approvals
			s := New(cfg)

			got := decodeAttention(t, getAttention(t, s, attnReader(""), ""))
			if len(got.Items) != 1 || got.Items[0].Kind != attentionKindReviewGate || got.Items[0].Context.AnsweredOn != tc.want {
				t.Fatalf("items = %+v degraded = %+v, want one review_gate answered on %s", got.Items, got.Degraded, tc.want)
			}
			w := submitApproval(t, s, st.ID, `{"decision":"approve","comment":"checked"}`)
			refused := strings.Contains(w.Body.String(), "review_stage_managed_by_github")
			if refused != (tc.want == "github") {
				t.Errorf("approvals answered %d %s, want the managed-by-GitHub refusal = %v", w.Code, w.Body.String(), tc.want == "github")
			}
			// The decision row is the acceptance: the run fake has no stage
			// transition, so the response after it is not asserted.
			rows, err := approvals.ListForStage(t.Context(), st.ID)
			if err != nil || (len(rows) == 1) != (tc.want == "fishhawk") {
				t.Errorf("recorded decisions = %d err = %v (answered %d %s), want one only on fishhawk", len(rows), err, w.Code, w.Body.String())
			}
		})
	}
}

// TestAttention_HumanLedItemInABusyCampaign: work only a person can do is
// listed while the campaign still has other work, once per campaign, with only
// the ready refs and no invented wait time.
func TestAttention_HumanLedItemInABusyCampaign(t *testing.T) {
	runID := attnID(70)
	item := func(ref, autonomy string, state campaign.ItemState, deps ...string) *campaign.Item {
		it := &campaign.Item{ID: uuid.New(), IssueRef: ref, Autonomy: autonomy, State: state, DependsOn: deps}
		if state == campaign.ItemStateRunning {
			it.RunID = &runID
		}
		return it
	}
	for _, tc := range []struct {
		name  string
		state campaign.State
		items []*campaign.Item
		want  []string
	}{
		{"running beside agent work", campaign.StateRunning, []*campaign.Item{
			item("issue:1", "high", campaign.ItemStateSucceeded),
			item("issue:2", "high", campaign.ItemStateRunning),
			item("issue:3", "low", campaign.ItemStatePending, "issue:1"),
			item("issue:4", "low", campaign.ItemStatePending),
			item("issue:5", "low", campaign.ItemStateBlocked, "issue:2"),
		}, []string{"issue:3", "issue:4"}},
		{"not started yet", campaign.StatePending, []*campaign.Item{
			item("issue:1", "high", campaign.ItemStatePending), item("issue:2", "low", campaign.ItemStatePending),
		}, []string{"issue:2"}},
		{"paused", campaign.StatePaused, []*campaign.Item{
			item("issue:1", "high", campaign.ItemStatePaused), item("issue:2", "low", campaign.ItemStatePending),
		}, []string{"issue:2"}},
		{"human-led item still blocked", campaign.StateRunning, []*campaign.Item{
			item("issue:1", "high", campaign.ItemStateRunning), item("issue:2", "low", campaign.ItemStateBlocked, "issue:1"),
		}, nil},
		{"agent work only", campaign.StateRunning, []*campaign.Item{item("issue:1", "high", campaign.ItemStatePending)}, nil},
		{"finished", campaign.StateFailed, []*campaign.Item{item("issue:1", "low", campaign.ItemStatePending)}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAttnFixture()
			c := &campaign.Campaign{ID: attnID(60), Repo: "acme/app", EpicRef: "issue:900", State: tc.state, CreatedAt: attnT0, UpdatedAt: attnT0}
			f.campaigns.campaigns[c.ID] = c
			f.campaigns.itemsByCmp[c.ID] = tc.items
			got := decodeAttention(t, getAttention(t, New(f.config()), attnReader(""), ""))
			if len(got.Degraded) != 0 {
				t.Fatalf("degraded = %+v, want none", got.Degraded)
			}
			if tc.want == nil {
				if len(got.Items) != 0 {
					t.Fatalf("items = %+v, want none", got.Items)
				}
				return
			}
			if len(got.Items) != 1 || got.Items[0].Kind != attentionKindAttendHumanLed || !slices.Equal(got.Items[0].Context.HumanLedRefs, tc.want) {
				t.Fatalf("items = %+v, want one campaign item with %v", got.Items, tc.want)
			}
			if it := got.Items[0]; it.Since != nil || it.Context.Detail != attendHumanLedDetail(tc.want) {
				t.Errorf("since = %v detail = %q, want no time and the human-led guidance", it.Since, it.Context.Detail)
			}
		})
	}

	t.Run("unreadable items degrade without an item", func(t *testing.T) {
		f := newAttnFixture()
		f.campaigns.campaigns[attnID(60)] = &campaign.Campaign{ID: attnID(60), Repo: "acme/app", State: campaign.StateRunning}
		f.campaigns.itemsErr = errMCQStore
		got := decodeAttention(t, getAttention(t, New(f.config()), attnReader(""), ""))
		if len(got.Items) != 0 || len(got.Degraded) != 1 || got.Degraded[0].Reason != attentionDegradedCampaignItemsUnreadable {
			t.Errorf("items = %+v degraded = %+v, want only %s", got.Items, got.Degraded, attentionDegradedCampaignItemsUnreadable)
		}
	})
	t.Run("a cut scan degrades", func(t *testing.T) {
		f := newAttnFixture()
		for i := range attentionCampaignScanLimit + 1 {
			c := &campaign.Campaign{ID: attnID(3000 + i), Repo: "acme/app", State: campaign.StateRunning, CreatedAt: attnT0.Add(time.Duration(i) * time.Minute)}
			f.campaigns.campaigns[c.ID] = c
		}
		got := decodeAttention(t, getAttention(t, New(f.config()), attnReader(""), ""))
		if !attnHasDegraded(got, attentionDegradedCampaignScanTruncated, "") {
			t.Errorf("degraded = %+v, want %s", got.Degraded, attentionDegradedCampaignScanTruncated)
		}
	})
}

// TestAttention_Clarification_CarriesTheQuestions covers the readable question
// and the visible degrade that keeps the item.
func TestAttention_Clarification_CarriesTheQuestions(t *testing.T) {
	f := newAttnFixture()
	f.runs.seed(attnID(1), "acme/app", run.StateRunning, attnT0, "Ask")
	f.runs.addStage(attnID(1), attnID(2), run.StageTypePlan, run.StageStateAwaitingInput, attnT0)
	f.audit.seeded = append(f.audit.seeded, attnClarificationEntry(attnID(1), attnID(2), 1, attnT0))
	got := decodeAttention(t, getAttention(t, New(f.config()), attnReader(""), ""))
	want := []attentionQuestion{
		{ID: "auth-backend", Question: "Which auth backend should the new route use?", RecommendedDefault: "the existing session store"},
		{ID: "rollout", Question: "Ship it behind a flag?", RecommendedDefault: "no"},
	}
	if len(got.Items) != 1 || got.Items[0].Kind != attentionKindClarification || !slices.Equal(got.Items[0].Context.Questions, want) || len(got.Degraded) != 0 {
		t.Fatalf("items = %+v degraded = %+v, want one clarification with %+v", got.Items, got.Degraded, want)
	}

	for name, edit := range map[string]func(*Config){
		"read error":  func(*Config) { f.audit.listByCategoryErrCategory = "clarification_requested" },
		"no question": func(*Config) { f.audit.listByCategoryErrCategory = ""; f.audit.seeded = nil },
		"no store":    func(c *Config) { c.AuditRepo = nil },
	} {
		cfg := f.config()
		seeded := f.audit.seeded
		edit(&cfg)
		got := decodeAttention(t, getAttention(t, New(cfg), attnReader(""), ""))
		if len(got.Items) != 1 || got.Items[0].Context.Questions != nil || !attnHasDegraded(got, attentionDegradedClarificationUnreadable, attnID(1).String()) {
			t.Errorf("%s: items = %+v degraded = %+v, want the item kept and %s", name, got.Items, got.Degraded, attentionDegradedClarificationUnreadable)
		}
		f.audit.seeded, f.audit.listByCategoryErrCategory = seeded, ""
	}
}

// TestAttention_ScopeCompleteness covers the three shortfalls, the amendment
// park that is already listed as its amendment, and the amendment park whose
// amendments are all decided, which nothing else would show.
func TestAttention_ScopeCompleteness(t *testing.T) {
	amendPark := &run.ScopeCompletenessPark{PendingAmendmentIDs: []string{attnID(9).String()}}
	assertion := run.UnsatisfiedAssertion{Type: "file_contains", Path: "a.go", Literal: "x"}
	for _, tc := range []struct {
		name      string
		park      *run.ScopeCompletenessPark
		amendment scopeamendment.Status
		noStore   bool
		want      string
		degraded  string
	}{
		{name: "missing paths", park: &run.ScopeCompletenessPark{MissingPaths: []string{"a.go"}}, want: attentionKindScopeCompleteness},
		{name: "assertions", park: &run.ScopeCompletenessPark{UnsatisfiedAssertions: []run.UnsatisfiedAssertion{assertion}}, want: attentionKindScopeCompleteness},
		{name: "build required", park: &run.ScopeCompletenessPark{BuildRequiredPaths: []string{"b.go"}}, want: attentionKindScopeCompleteness},
		{name: "unreadable park", want: attentionKindScopeCompleteness, degraded: attentionDegradedScopeParkUnreadable},
		{name: "amendment pending", park: amendPark, amendment: scopeamendment.StatusPending, want: attentionKindScopeAmendment},
		{name: "amendment decided, not resumed", park: amendPark, amendment: scopeamendment.StatusApproved, want: attentionKindScopeCompleteness},
		{name: "amendments unreadable", park: amendPark, noStore: true, degraded: attentionDegradedAmendmentStoreUnconfigured},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAttnFixture()
			f.runs.seed(attnID(1), "acme/app", run.StateRunning, attnT0, "Scope")
			f.runs.addStage(attnID(1), attnID(2), run.StageTypeImplement, run.StageStateAwaitingScopeDecision, attnT0).ScopeCompletenessPark = tc.park
			if tc.amendment != "" {
				f.amends.rows[attnID(9)] = &scopeamendment.Amendment{ID: attnID(9), RunID: attnID(1), StageID: attnID(2), Status: tc.amendment, RequestedAt: attnT0}
				f.amends.order = append(f.amends.order, attnID(9))
			}
			cfg := f.config()
			if tc.noStore {
				cfg.ScopeAmendmentRepo = nil
			}
			got := decodeAttention(t, getAttention(t, New(cfg), attnReader(""), ""))
			if kinds := strings.Join(attnKinds(got.Items), ","); kinds != tc.want {
				t.Fatalf("kinds = %q, want %q", kinds, tc.want)
			}
			if (tc.degraded == "") != (len(got.Degraded) == 0) || (tc.degraded != "" && !attnHasDegraded(got, tc.degraded, "")) {
				t.Errorf("degraded = %+v, want %q", got.Degraded, tc.degraded)
			}
			if tc.want == attentionKindScopeCompleteness && tc.park != nil {
				c := got.Items[0].Context
				if !slices.Equal(c.MissingPaths, tc.park.MissingPaths) || !slices.Equal(c.UnsatisfiedAssertions, tc.park.UnsatisfiedAssertions) || !slices.Equal(c.BuildRequiredPaths, tc.park.BuildRequiredPaths) {
					t.Errorf("context = %+v, want the park's shortfall %+v", c, tc.park)
				}
			}
		})
	}
}

// TestAttention_Since_AbsentWhenNeverRecorded (#6519): a stage parked before
// the time was recorded has no `since` key, whatever other times it carries,
// and sorts ahead of the timed items of its kind.
func TestAttention_Since_AbsentWhenNeverRecorded(t *testing.T) {
	f := newAttnFixture()
	f.seedPlanGateRun(attnID(1), attnID(2), "acme/app", run.StateRunning, attnT0)
	f.seedPlanGateRun(attnID(3), attnID(4), "acme/app", run.StateRunning, attnT0.Add(time.Hour))
	legacy := f.runs.stages[attnID(3)][0]
	legacy.StateEnteredAt, legacy.StartedAt, legacy.DispatchedAt, legacy.UpdatedAt = nil, &attnT0, &attnT0, attnT0
	items := attnRawItems(t, getAttention(t, New(f.config()), attnReader(""), ""))
	if len(items) != 2 || items[0]["stage_id"] != attnID(4).String() {
		t.Fatalf("items = %v, want the untimed stage first", items)
	}
	if since, present := items[0]["since"]; present {
		t.Errorf("since = %v, want the key absent when the time is unknown", since)
	}
	if want := attnT0.Add(time.Minute).Format(time.RFC3339); items[1]["since"] != want {
		t.Errorf("since = %v, want %s", items[1]["since"], want)
	}
}

// attnDeclaredStrings parses the string constants matching keep out of Go files.
func attnDeclaredStrings(t *testing.T, glob string, keep func(name, typ string) bool) map[string]string {
	t.Helper()
	files, err := filepath.Glob(glob)
	if err != nil || len(files) == 0 {
		t.Fatalf("glob %s: %d files, %v", glob, len(files), err)
	}
	out := map[string]string{}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range parsed.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, sp := range gd.Specs {
				vs := sp.(*ast.ValueSpec)
				typ := ""
				if id, ok := vs.Type.(*ast.Ident); ok {
					typ = id.Name
				}
				for i, name := range vs.Names {
					if !keep(name.Name, typ) {
						continue
					}
					lit, ok := vs.Values[i].(*ast.BasicLit)
					if !ok {
						t.Fatalf("%s: %s is not a string literal", path, name.Name)
					}
					value, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					out[name.Name] = value
				}
			}
		}
	}
	return out
}

// TestAttentionCoverage_EveryWaitHasADisposition (#6518) reads the declared
// stage states, campaign states and campaign awaiting reasons from source. A new one fails here
// until attention_coverage.go lists it or says why it is not listed.
func TestAttentionCoverage_EveryWaitHasADisposition(t *testing.T) {
	states := attnDeclaredStrings(t, filepath.Join(pkgSrcDir, "..", "run", "*.go"), func(_, typ string) bool { return typ == "StageState" })
	reasons := attnDeclaredStrings(t, filepath.Join(pkgSrcDir, "*.go"), func(name, _ string) bool { return strings.HasPrefix(name, "awaitingReason") })
	campaignStates := attnDeclaredStrings(t, filepath.Join(pkgSrcDir, "..", "campaign", "*.go"), func(_, typ string) bool { return typ == "State" })
	byCampaignState := map[string]attentionDisposition{}
	for st, d := range attentionCampaignStates {
		byCampaignState[string(st)] = d
		if scanned := slices.Contains(attentionCampaignScanStates, st); scanned != (d.NotListed == "") {
			t.Errorf("campaign state %s: scanned = %v, disposition %+v", st, scanned, d)
		}
	}
	byState := map[string]attentionDisposition{}
	for st, d := range attentionStageStates {
		byState[string(st)] = d
	}
	for table, c := range map[string]struct {
		declared map[string]string
		entries  map[string]attentionDisposition
	}{
		"attentionStageStates":     {states, byState},
		"attentionCampaignStates":  {campaignStates, byCampaignState},
		"attentionAwaitingReasons": {reasons, attentionAwaitingReasons},
	} {
		if len(c.declared) != len(c.entries) {
			t.Errorf("%s has %d entries for %d declared constants", table, len(c.entries), len(c.declared))
		}
		for name, value := range c.declared {
			d, ok := c.entries[value]
			if !ok {
				t.Errorf("%s (%q) is neither listed nor excluded: add it to %s in attention_coverage.go", name, value, table)
				continue
			}
			if (len(d.Kinds) > 0) == (d.NotListed != "") {
				t.Errorf("%s: disposition %+v must be listed or excluded, not both or neither", name, d)
			}
			for _, k := range d.Kinds {
				if attentionPriority[k] == 0 {
					t.Errorf("%s: %q is not an item kind", name, k)
				}
			}
		}
	}

	// The campaign classifier's own verdict: a stage state it calls a wait on
	// a human may be excluded only as driving work.
	for st, d := range attentionStageStates {
		blk := classifyCampaignItemAwaiting(&run.Run{}, []*run.Stage{{Type: run.StageTypeImplement, State: st}})
		if blk.Kind == awaitingKindHuman && d.NotListed != "" && d.NotListed != attentionDrivingWork {
			t.Errorf("%s waits on a human (%s) but is excluded as %q", st, blk.Reason, d.NotListed)
		}
	}
}

// TestAttentionCoverage_TablesMatchTheQueue drives each stage state through
// the handler: a parked state the table lists yields one of its kinds, and an
// excluded state yields nothing.
func TestAttentionCoverage_TablesMatchTheQueue(t *testing.T) {
	stageType := map[run.StageState]run.StageType{
		run.StageStateAwaitingApproval:       run.StageTypeReview,
		run.StageStateAwaitingInput:          run.StageTypePlan,
		run.StageStateAwaitingDeployApproval: run.StageTypeDeploy,
	}
	// Listed through a sibling record (an amendment row, an acceptance
	// verdict), not through the stage state alone.
	viaSibling := []run.StageState{run.StageStateRunning, run.StageStateSucceeded}
	for st, d := range attentionStageStates {
		typ := stageType[st]
		if typ == "" {
			typ = run.StageTypeImplement
		}
		f := newAttnFixture()
		f.runs.seed(attnID(1), "acme/app", run.StateRunning, attnT0, "Run")
		f.runs.addStage(attnID(1), attnID(2), typ, st, attnT0)
		got := attnKinds(decodeAttention(t, getAttention(t, New(f.config()), attnReader(""), "")).Items)
		if d.NotListed != "" || slices.Contains(viaSibling, st) {
			if len(got) != 0 {
				t.Errorf("%s: kinds = %v, want none (%s)", st, got, d.NotListed)
			}
			continue
		}
		if len(got) != 1 || !slices.Contains(d.Kinds, got[0]) {
			t.Errorf("%s: kinds = %v, want one of %v", st, got, d.Kinds)
		}
	}
}
