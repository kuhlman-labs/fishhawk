package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

// GET /v0/attention (E40.1 / #1713) is the cross-run "Needs You" queue: one
// prioritized, account- and repo-narrowed list of every decision currently
// parked on a human followed by the eligible caller's captain inbox. This
// projection writes nothing, mints no audit entry and reuses the derivations
// (acceptanceGateState, buildGateView, campaign.NextEligible) rather than
// re-deriving any gate rule. Long-form contract: backend/internal/server/README.md
// § "Attention queue".
//
// Each parked read beyond the run scan degrades independently. A nil store
// or per-run read error adds a reason to degraded[] and drops only that
// contribution. Only the run repository is required. Completeness is never
// silent — bounded scans (active runs, succeeded checks, campaigns) and the gate-view budget
// report when they bite. The inbox reports its own gaps separately.

const (
	// attentionRunScanLimit bounds the candidate non-terminal runs scanned per
	// request (pending + running combined). A bite sets truncated=true.
	attentionRunScanLimit = 100
	// Independent of the active run budget, and applied before repo filtering.
	attentionSucceededCheckLimit = 100
	// attentionGateViewBudget bounds the per-request buildGateView calls (each
	// is several audit reads). Runs past the budget contribute no
	// reviewer-raised concern items and a gate_view_budget_exhausted degraded
	// entry names how many; their open server-check concerns are still listed
	// directly (ADR-143 D1 / #5228).
	attentionGateViewBudget = 25
	// attentionCampaignScanLimit bounds the campaigns scanned in EACH state of
	// attentionCampaignScanStates, one item read per campaign. A bite appends
	// the campaign_scan_truncated degraded reason.
	attentionCampaignScanLimit = 50

	attentionDefaultLimit = 100
	attentionMaxLimit     = 500
)

// Attention item kinds — a closed set mirrored by the OpenAPI
// AttentionItem.kind enum. attention_coverage.go maps every stage state and
// campaign awaiting reason to one of them, or to why it is not listed.
const (
	attentionKindPlanGate              = "plan_gate"
	attentionKindClarification         = "clarification"
	attentionKindScopeAmendment        = "scope_amendment"
	attentionKindScopeCompleteness     = "scope_completeness"
	attentionKindDeployApproval        = "deploy_approval"
	attentionKindAcceptanceDisposition = "acceptance_disposition"
	attentionKindSplitVerdict          = "split_verdict"
	attentionKindPagedConcern          = "paged_concern"
	attentionKindReviewGate            = "review_gate"
	attentionKindAttendHumanLed        = "attend_human_led_campaign"
	attentionKindCaptainRequest        = "captain_request"
	attentionKindCrewEscalation        = "crew_escalation"
)

// attentionPriority is the fixed rank table (1 = most urgent). Parked items sort by
// (priority ASC, since ASC, id ASC), so the order is total and stable. The
// kinds that hold up an agent mid-work come before the ones that hold up
// finished work. Both priority 11 kinds retain the combined Desk order.
var attentionPriority = map[string]int{
	attentionKindPlanGate:              1,
	attentionKindClarification:         2,
	attentionKindScopeAmendment:        3,
	attentionKindScopeCompleteness:     4,
	attentionKindDeployApproval:        5,
	attentionKindAcceptanceDisposition: 6,
	attentionKindSplitVerdict:          7,
	attentionKindPagedConcern:          8,
	attentionKindReviewGate:            9,
	attentionKindAttendHumanLed:        10,
	attentionKindCaptainRequest:        11,
	attentionKindCrewEscalation:        11,
}

// Degraded reasons — machine-readable names for a contribution the response
// could not include. Mirrored by the OpenAPI AttentionDegraded.reason enum.
const (
	attentionDegradedConcernStoreUnconfigured   = "concern_store_unconfigured"
	attentionDegradedAmendmentStoreUnconfigured = "scope_amendment_store_unconfigured"
	attentionDegradedCampaignStoreUnconfigured  = "campaign_store_unconfigured"
	attentionDegradedStageReadFailed            = "stage_read_failed"
	attentionDegradedAcceptanceUnreadable       = "acceptance_state_unreadable"
	attentionDegradedAmendmentReadFailed        = "scope_amendment_read_failed"
	attentionDegradedConcernReadFailed          = "concern_read_failed"
	attentionDegradedGateViewHistoryIncomplete  = "gate_view_history_incomplete"
	attentionDegradedGateViewBudgetExhausted    = "gate_view_budget_exhausted"
	attentionDegradedPlanSummaryUnavailable     = "plan_summary_unavailable"
	attentionDegradedPlanReviewsUnreadable      = "plan_reviews_unreadable"
	attentionDegradedCampaignReadFailed         = "campaign_read_failed"
	attentionDegradedCampaignScanTruncated      = "campaign_scan_truncated"
	attentionDegradedCampaignItemsUnreadable    = "campaign_items_unreadable"
	attentionDegradedClarificationUnreadable    = "clarification_unreadable"
	attentionDegradedScopeParkUnreadable        = "scope_park_unreadable"
	attentionDegradedReviewGateUndetermined     = "review_gate_undetermined"
)

// attentionResponse is the GET /v0/attention body.
type attentionResponse struct {
	Items    []attentionItem     `json:"items"`
	Degraded []attentionDegraded `json:"degraded"`
	// Truncated is true when the active run or succeeded check scan overflowed
	// or the parked list was cut at ?limit. Campaign-scan truncation is reported
	// as a campaign_scan_truncated degraded entry instead.
	Truncated    bool            `json:"truncated"`
	ScannedRuns  int             `json:"scanned_runs"`
	CaptainInbox *attentionInbox `json:"captain_inbox,omitempty"`
}

// attentionDegraded names one contribution the response could not include.
type attentionDegraded struct {
	Reason     string `json:"reason"`
	RunID      string `json:"run_id,omitempty"`
	CampaignID string `json:"campaign_id,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

// attentionItem is one parked decision, captain request or crew reference.
type attentionItem struct {
	// ID is the parked subject's identity (the final parked tiebreak) or
	// the inbox kind followed by a colon and its request ID or sequence.
	ID          string           `json:"id"`
	Kind        string           `json:"kind"`
	Priority    int              `json:"priority"`
	RunID       string           `json:"run_id,omitempty"`
	CampaignID  string           `json:"campaign_id,omitempty"`
	StageID     string           `json:"stage_id,omitempty"`
	ConcernID   string           `json:"concern_id,omitempty"`
	AmendmentID string           `json:"amendment_id,omitempty"`
	Repo        string           `json:"repo"`
	Title       string           `json:"title"`
	Context     attentionContext `json:"context"`
	// DetailPath is the parked decision's SPA-relative link target: /runs/{id},
	// /runs/{id}/stages/{id} or /campaigns/{id}. Emitted server-side so the
	// link rules live in one place.
	DetailPath string `json:"detail_path,omitempty"`
	// Since is when the wait began (#6519). Absent for crew references
	// and waits with no recorded time.
	Since *time.Time `json:"since,omitempty"`
}

// attentionContext is the one-screen decision context. Which fields are set
// depends on the item kind (see the OpenAPI AttentionContext schema).
type attentionContext struct {
	CaptainRequest any                  `json:"captain_request,omitempty"`
	CrewEscalation *escalationReference `json:"crew_escalation,omitempty"`
	// plan_gate
	PlanSummary    string                   `json:"plan_summary,omitempty"`
	ReviewVerdicts []attentionReviewVerdict `json:"review_verdicts,omitempty"`
	// scope_amendment
	Reason         string                     `json:"reason,omitempty"`
	RequestedPaths []scopeamendment.PathEntry `json:"requested_paths,omitempty"`
	// clarification: the agent's parked questions, in declared order.
	Questions []attentionQuestion `json:"questions,omitempty"`
	// scope_completeness: the shortfall that parked the stage. At most one of
	// the three is set (run.ScopeCompletenessPark).
	MissingPaths          []string                   `json:"missing_paths,omitempty"`
	UnsatisfiedAssertions []run.UnsatisfiedAssertion `json:"unsatisfied_assertions,omitempty"`
	BuildRequiredPaths    []string                   `json:"build_required_paths,omitempty"`
	// review_gate
	PullRequestURL string `json:"pull_request_url,omitempty"`
	// AnsweredOn is where the gate takes its answer (attentionAnsweredOn*).
	AnsweredOn string `json:"answered_on,omitempty"`
	// acceptance_disposition
	Verdict         string `json:"verdict,omitempty"`
	CriteriaFailed  *int   `json:"criteria_failed,omitempty"`
	CriteriaSkipped *int   `json:"criteria_skipped,omitempty"`
	// FailedCriteria names WHICH criteria failed plus each one's
	// decision-relevant explanation (the request whose response the failing
	// assertion evaluated), so the acceptance card conveys the disposition
	// without a detail-page fetch. Empty when the outcome carries no agreeing
	// transcript (a legacy verdict, or a transcript suppressed for disagreeing
	// with the verdict rows).
	FailedCriteria []attentionFailedCriterion `json:"failed_criteria,omitempty"`
	// split_verdict / paged_concern; StageKind also on deploy_approval and
	// review_gate
	StageKind      string   `json:"stage_kind,omitempty"`
	Severity       string   `json:"severity,omitempty"`
	Category       string   `json:"category,omitempty"`
	ReviewerModel  string   `json:"reviewer_model,omitempty"`
	Note           string   `json:"note,omitempty"`
	NewEvidence    string   `json:"new_evidence,omitempty"`
	DisputeReasons []string `json:"dispute_reasons,omitempty"`
	// ConfirmationNote is a split verdict's other side: the note of the newest
	// re-review that recorded the still-open concern as confirmed resolved.
	ConfirmationNote string `json:"confirmation_note,omitempty"`
	// Provenance is the open row's provenance: concern.ProvenanceServerCheck
	// ("server_check") for a concern a deterministic server check raised,
	// absent for a reviewer-raised one. A server-check concern can be cleared
	// only from a Web UI session (ADR-143 D1), so the panel marks it.
	Provenance string `json:"provenance,omitempty"`
	// WaiveProposal is the PENDING agent waive proposal on a server-check
	// paged_concern (ADR-143 A1, #5229), the gate view's waive_proposal
	// shape: present only when the proposal is live at the current recorded
	// run head. It is set on BOTH server-check paths (the parked-gate gate
	// view and the direct listing). A read failure omits it, so the panel
	// never offers Confirm on an unreadable proposal state. Its reason,
	// evidence and tradeoff cost are agent-authored and rendered as text.
	WaiveProposal *waiveProposalView `json:"waive_proposal,omitempty"`
	// attend_human_led_campaign
	EpicRef      string   `json:"epic_ref,omitempty"`
	HumanLedRefs []string `json:"human_led_refs,omitempty"`
	// Detail is shared prose: the campaign next-action detail.
	Detail string `json:"detail,omitempty"`
}

// attentionQuestion is one question an agent parked on.
type attentionQuestion struct {
	ID                 string `json:"id"`
	Question           string `json:"question"`
	RecommendedDefault string `json:"recommended_default,omitempty"`
}

// attentionReviewVerdict is one recorded plan-review verdict.
type attentionReviewVerdict struct {
	ReviewerModel string `json:"reviewer_model,omitempty"`
	// Persona is empty for a standard reviewer. A persona can run on the same
	// model as one, so the model alone does not tell two verdicts apart.
	Persona      string `json:"persona,omitempty"`
	Verdict      string `json:"verdict"`
	ConcernCount int    `json:"concern_count"`
}

// attentionFailedCriterion is one failed acceptance criterion: its id and the
// request whose response the failing assertion evaluated (method, path,
// status) — the decision-relevant explanation carried inline on the card. The
// request fields are empty when the failed criterion recorded no requests
// (FailingRequest was null in the transcript summary).
type attentionFailedCriterion struct {
	ID     string `json:"id"`
	Method string `json:"method,omitempty"`
	Path   string `json:"path,omitempty"`
	Status int    `json:"status,omitempty"`
}

// attentionCollector accumulates items and degraded reasons for one request.
type attentionCollector struct {
	items    []attentionItem
	degraded []attentionDegraded
}

func (c *attentionCollector) degrade(reason, runID, campaignID, detail string) {
	c.degraded = append(c.degraded, attentionDegraded{Reason: reason, RunID: runID, CampaignID: campaignID, Detail: detail})
}

func (c *attentionCollector) add(it attentionItem) {
	it.Priority = attentionPriority[it.Kind]
	c.items = append(c.items, it)
}

// handleListAttention implements GET /v0/attention.
//
// Auth: the items carry FULL reviewer concern prose (as the gate view does),
// so the read requires the same read scope as GET /v0/runs/{id}/gate-view
// (scopeGateViewRead); cookie-session operators bypass scope enforcement per
// requireWriteScope's contract. Narrowing mirrors handleListRuns exactly: the
// caller's Identity.AccountID bounds the run and campaign scans, and the
// repo-visibility filter drops rows the caller cannot read — a filter fault
// fails the WHOLE request CLOSED (503), never a partially-narrowed page.
func (s *Server) handleListAttention(w http.ResponseWriter, r *http.Request) {
	var list attentionListFunc
	if desk := s.cfg.CaptainRequestDesk; desk != nil {
		list = desk.List
	}
	s.listAttention(w, r, list)
}

func (s *Server) listAttention(w http.ResponseWriter, r *http.Request, list attentionListFunc) {
	if !s.requireWriteScope(w, r, scopeGateViewRead) {
		return
	}
	if s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "run_repo_unconfigured",
			"attention endpoint requires a configured run repository", nil)
		return
	}
	limit, err := parseLimit(r.URL.Query().Get("limit"), attentionDefaultLimit, attentionMaxLimit)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			err.Error(), map[string]any{"field": "limit"})
		return
	}
	ctx := r.Context()
	accountFilter := IdentityFrom(ctx).AccountID

	// ListRunsFilter.State is a single string, so the non-terminal candidate
	// set costs two scans. Each asks for one row past the cap so a bite is
	// observable without a COUNT, and asks for the OLDEST rows (#6518): the
	// longest-waiting runs must be the ones a bite keeps.
	var candidates []*run.Run
	for _, st := range []run.State{run.StatePending, run.StateRunning} {
		rows, lerr := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{
			State:     string(st),
			AccountID: accountFilter,
			// Newest-first here would drop the longest-parked runs in SQL,
			// where the merge below cannot get them back.
			OldestFirst: true,
			Limit:       attentionRunScanLimit + 1,
		})
		if lerr != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"list runs failed", map[string]any{"error": lerr.Error()})
			return
		}
		candidates = append(candidates, rows...)
	}
	// Oldest first across both states, then the same bound over the merge.
	sort.SliceStable(candidates, func(i, j int) bool {
		if !candidates[i].CreatedAt.Equal(candidates[j].CreatedAt) {
			return candidates[i].CreatedAt.Before(candidates[j].CreatedAt)
		}
		return candidates[i].ID.String() < candidates[j].ID.String()
	})
	resp := attentionResponse{}
	if len(candidates) > attentionRunScanLimit {
		candidates = candidates[:attentionRunScanLimit]
		resp.Truncated = true
	}

	filter, ok := s.requestRepoFilter(w, r)
	if !ok {
		return
	}
	var visible []*run.Run
	for _, ru := range candidates {
		allowed, ferr := filter.allows(ctx, ru.Repo)
		if ferr != nil {
			s.writeRepoFilterUnavailable(w, r)
			return
		}
		if !allowed {
			continue
		}
		visible = append(visible, ru)
	}
	resp.ScannedRuns = len(visible)

	col := &attentionCollector{}
	if s.cfg.ConcernRepo == nil {
		col.degrade(attentionDegradedConcernStoreUnconfigured, "", "", "")
	}
	if s.cfg.ScopeAmendmentRepo == nil {
		col.degrade(attentionDegradedAmendmentStoreUnconfigured, "", "", "")
	}
	gateViews, overBudget := 0, 0
	for _, ru := range visible {
		s.collectRunAttention(ctx, ru, col, &gateViews, &overBudget)
	}
	if overBudget > 0 {
		col.degrade(attentionDegradedGateViewBudgetExhausted, "", "",
			fmt.Sprintf("%d run(s) with open reviewer-raised concerns past the %d-run gate-view budget contributed no reviewer concern items (server-check concerns are still listed)", overBudget, attentionGateViewBudget))
	}

	if s.cfg.ConcernRepo != nil && !s.collectSucceededServerChecks(w, r, filter, accountFilter, col, &resp) {
		return
	}

	// The campaign scan applies the SAME fail-closed repo filter: a filter
	// fault is a 503 here exactly as for runs.
	if !s.collectCampaignAttention(ctx, w, r, filter, accountFilter, col) {
		return
	}

	sort.SliceStable(col.items, func(i, j int) bool {
		a, b := col.items[i], col.items[j]
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		if c := compareAttentionSince(a.Since, b.Since); c != 0 {
			return c < 0
		}
		return a.ID < b.ID
	})
	if len(col.items) > limit {
		col.items = col.items[:limit]
		resp.Truncated = true
	}
	resp.Items = col.items
	if resp.Items == nil {
		resp.Items = []attentionItem{}
	}
	resp.Degraded = col.degraded
	if resp.Degraded == nil {
		resp.Degraded = []attentionDegraded{}
	}
	// After the cut, so that an item nobody sees costs no lookup, and with the
	// captain requests first: a person copies their commands.
	viewer := s.newRunLineageViewer(ctx)
	if list != nil && captainRequestRefusedActor(IdentityFrom(ctx).Subject) == "" {
		if !s.appendAttentionInbox(w, r, filter, list, limit, &resp, viewer) {
			return
		}
	}
	viewer.projectAttentionPoints(resp.Items)
	for i := range resp.Items {
		viewer.projectAttention(&resp.Items[i])
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// A run can finish between the active and succeeded reads. Keep any
// already rendered gate item, including its dispute context and gate link.
func (s *Server) collectSucceededServerChecks(w http.ResponseWriter, r *http.Request, filter *repoFilter, accountID string, col *attentionCollector, resp *attentionResponse) bool {
	ctx := r.Context()
	rows, err := s.cfg.ConcernRepo.ListSucceededServerChecks(ctx, accountID, attentionSucceededCheckLimit+1)
	if err != nil {
		s.cfg.Logger.WarnContext(ctx, "attention: succeeded-run concern read failed", "err", err)
		col.degrade(attentionDegradedConcernReadFailed, "", "", "could not read server checks on succeeded runs")
		return true
	}
	if len(rows) > attentionSucceededCheckLimit {
		resp.Truncated = true
		rows = rows[:attentionSucceededCheckLimit]
	}
	emitted := make(map[string]bool)
	for _, it := range col.items {
		emitted[it.ConcernID] = true
	}

	// Creation times interleave across runs. Fold proposals once per run.
	type group struct {
		ru    run.Run
		title string
		open  []*concern.Concern
	}
	groups := make(map[uuid.UUID]*group)
	for _, row := range rows {
		allowed, err := filter.allows(ctx, row.Repo)
		if err != nil {
			s.writeRepoFilterUnavailable(w, r)
			return false
		}
		if !allowed {
			continue
		}
		c := row.Concern
		if emitted[c.ID.String()] {
			continue
		}
		g := groups[c.RunID]
		if g == nil {
			g = &group{ru: run.Run{ID: c.RunID, Repo: row.Repo}, title: workTitle(c.RunID, row.IssueTitle, row.TriggerRef)}
			groups[c.RunID] = g
		}
		g.open = append(g.open, c)
	}
	for _, g := range groups {
		s.collectServerCheckConcerns(ctx, &g.ru, g.title, g.open, col)
	}
	return true
}

// collectRunAttention derives every item one active run contributes. Each derivation
// is independent: a read failure degrades only its own contribution.
func (s *Server) collectRunAttention(ctx context.Context, ru *run.Run, col *attentionCollector, gateViews, overBudget *int) {
	runID := ru.ID.String()
	title := attentionRunTitle(ru)
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, ru.ID)
	if err != nil {
		// Without stages no gate derivation is possible; the amendment read
		// below does not need them, but a run whose stages are unreadable is
		// reported once and skipped whole so the page never half-describes it.
		col.degrade(attentionDegradedStageReadFailed, runID, "", err.Error())
		return
	}

	var reviewGate *run.Stage
	var scopeParks []*run.Stage
	for _, st := range stages {
		switch st.State {
		case run.StageStateAwaitingApproval:
			switch st.Type {
			case run.StageTypePlan:
				col.add(s.planGateItem(ctx, ru, st, title, col))
			case run.StageTypeImplement, run.StageTypeReview:
				if reviewGate == nil {
					reviewGate = st
				}
			}
		case run.StageStateAwaitingInput:
			col.add(s.clarificationItem(ctx, ru, st, title, col))
		case run.StageStateAwaitingDeployApproval:
			it := attentionStageItem(attentionKindDeployApproval, ru, st, title)
			it.Context.StageKind = string(st.Type)
			col.add(it)
		case run.StageStateAwaitingScopeDecision:
			// Decided below, once the pending amendments are known.
			scopeParks = append(scopeParks, st)
		}
	}

	// (b) acceptance disposition parked at triage.
	gate, aerr := s.acceptanceGateState(ctx, ru, stages)
	if aerr != nil {
		col.degrade(attentionDegradedAcceptanceUnreadable, runID, "", aerr.Error())
	} else if gate == acceptanceGateTriage {
		col.add(s.acceptanceItem(ctx, ru, stages, title, col))
	}

	// (c) pending scope amendments, then the scope-decision parks. A park that
	// is only a pending amendment (#5412) is listed as that amendment, never
	// twice; with the amendments unreadable the degraded entry stands for it.
	// Such a park with NO amendment left pending should have resumed on its
	// own, so it is listed rather than left out of sight.
	amendmentsRead := false
	pendingAmendment := map[uuid.UUID]bool{}
	if s.cfg.ScopeAmendmentRepo != nil {
		rows, lerr := s.cfg.ScopeAmendmentRepo.ListByRun(ctx, ru.ID)
		if lerr != nil {
			col.degrade(attentionDegradedAmendmentReadFailed, runID, "", lerr.Error())
		}
		amendmentsRead = lerr == nil
		for _, a := range rows {
			if a.Status != scopeamendment.StatusPending {
				continue
			}
			pendingAmendment[a.StageID] = true
			requested := a.RequestedAt
			col.add(attentionItem{
				ID:          a.ID.String(),
				Kind:        attentionKindScopeAmendment,
				RunID:       runID,
				StageID:     a.StageID.String(),
				AmendmentID: a.ID.String(),
				Repo:        ru.Repo,
				Title:       title,
				Context:     attentionContext{Reason: a.Reason, RequestedPaths: a.Paths},
				DetailPath:  "/runs/" + runID + "/stages/" + a.StageID.String(),
				Since:       &requested,
			})
		}
	}
	for _, st := range scopeParks {
		if st.ScopeCompletenessPark.IsAmendmentPark() && (!amendmentsRead || pendingAmendment[st.ID]) {
			continue
		}
		col.add(scopeCompletenessItem(ru, st, title, col))
	}

	// (d) open concerns. The read runs for EVERY scanned run (ADR-143 D1 /
	// #5228): a server-check concern can be cleared only from the Web UI
	// session, so the panel must reach it whether or not a gate is parked and
	// even past the gate-view budget. Reviewer-raised concerns keep the
	// parked-gate rule: they surface only through a parked implement/review
	// gate's gate view, within the budget.
	if s.cfg.ConcernRepo == nil {
		return
	}
	open, cerr := s.cfg.ConcernRepo.ListOpenByRun(ctx, ru.ID)
	if cerr != nil {
		col.degrade(attentionDegradedConcernReadFailed, runID, "", cerr.Error())
		return
	}
	if len(open) == 0 {
		// (e) a parked review gate with nothing open against it: listed only
		// when a person is really next. An unreadable acceptance state was
		// already degraded above and leaves that undecidable.
		if reviewGate != nil && aerr == nil {
			s.collectReviewGate(ctx, ru, reviewGate, stages, gate, title, col)
		}
		return
	}
	if reviewGate != nil {
		if *gateViews < attentionGateViewBudget {
			*gateViews++
			s.collectGateViewConcerns(ctx, ru, reviewGate, title, open, col)
			return
		}
		// Past the budget only the reviewer-raised concerns go unlisted: the
		// degraded count names the runs that lost them. Server-check rows are
		// listed directly below.
		for _, c := range open {
			if !c.IsServerCheck() {
				*overBudget++
				break
			}
		}
	}
	s.collectServerCheckConcerns(ctx, ru, title, open, col)
}

// collectGateViewConcerns emits the split_verdict / paged_concern items of a
// run parked at an implement/review gate, from that gate's gate view. Each
// item's context carries the open row's provenance so the panel can mark a
// server-check concern.
func (s *Server) collectGateViewConcerns(ctx context.Context, ru *run.Run, reviewGate *run.Stage, title string, open []*concern.Concern, col *attentionCollector) {
	runID := ru.ID.String()
	gv := s.buildGateView(ctx, ru.ID, "", open)
	if gv.HistoryIncomplete {
		col.degrade(attentionDegradedGateViewHistoryIncomplete, runID, "", strings.Join(gv.HistoryGaps, ","))
	}
	since := map[uuid.UUID]*time.Time{}
	provenance := map[uuid.UUID]string{}
	for _, c := range open {
		created := c.CreatedAt
		since[c.ID] = &created
		provenance[c.ID] = c.Provenance
	}
	for _, c := range gv.Open {
		kind := attentionKindPagedConcern
		var reasons []string
		var confirmation string
		if c.Disputed {
			kind = attentionKindSplitVerdict
			for _, d := range c.Disputes {
				reasons = append(reasons, d.VetoReason)
			}
			// The other side of the split: the newest recorded confirmation.
			for _, res := range c.Resolutions {
				if res.Resolution == "confirmed" {
					confirmation = res.Note
				}
			}
		}
		col.add(attentionItem{
			ID:         c.ID.String(),
			Kind:       kind,
			RunID:      runID,
			StageID:    reviewGate.ID.String(),
			ConcernID:  c.ID.String(),
			Repo:       ru.Repo,
			Title:      title,
			DetailPath: "/runs/" + runID + "/stages/" + reviewGate.ID.String(),
			Since:      since[c.ID],
			Context: attentionContext{
				StageKind:        c.StageKind,
				Severity:         c.Severity,
				Category:         c.Category,
				ReviewerModel:    c.ReviewerModel,
				Note:             c.Note,
				NewEvidence:      c.NewEvidence,
				DisputeReasons:   reasons,
				ConfirmationNote: confirmation,
				Provenance:       provenance[c.ID],
				// The gate view's own pending-proposal fold (ADR-143 A1,
				// #5229); nil when none is pending or its read failed.
				WaiveProposal: c.WaiveProposal,
			},
		})
	}
}

// collectServerCheckConcerns lists each open server_check row directly, with
// no gate view: the path for a run with no parked implement/review gate, or a
// parked run past the gate-view budget, or an eligible succeeded run.
// The item points at the row's own stage. Reviewer-raised rows are skipped
// (the parked-gate rule). Each item carries its pending waive proposal
// (ADR-143 A1, #5229) from one
// pendingWaiveProposals read, which reads the chain only when an open
// server_check row exists; a read failure WARN-logs and omits every block.
func (s *Server) collectServerCheckConcerns(ctx context.Context, ru *run.Run, title string, open []*concern.Concern, col *attentionCollector) {
	runID := ru.ID.String()
	proposals, perr := s.pendingWaiveProposals(ctx, ru.ID, open)
	if perr != nil {
		s.cfg.Logger.WarnContext(ctx, "attention: waive proposal read failed; omitting waive_proposal",
			"run_id", runID, "err", perr)
	}
	for _, c := range open {
		if !c.IsServerCheck() {
			continue
		}
		var proposal *waiveProposalView
		if p := proposals[c.ID]; p != nil {
			v := p.view()
			proposal = &v
		}
		created := c.CreatedAt
		col.add(attentionItem{
			ID:         c.ID.String(),
			Kind:       attentionKindPagedConcern,
			RunID:      runID,
			StageID:    c.StageID.String(),
			ConcernID:  c.ID.String(),
			Repo:       ru.Repo,
			Title:      title,
			DetailPath: "/runs/" + runID + "/stages/" + c.StageID.String(),
			Since:      &created,
			Context: attentionContext{
				StageKind:     c.StageKind,
				Severity:      c.Severity,
				Category:      c.Category,
				Note:          c.Note,
				NewEvidence:   c.NewEvidence,
				Provenance:    c.Provenance,
				WaiveProposal: proposal,
			},
		})
	}
}

// planGateItem builds the plan_gate item: the plan's summary line plus the
// recorded plan-review verdicts. Both reads degrade visibly and never drop the
// item — a parked plan gate is shown even when its context is unreadable.
func (s *Server) planGateItem(ctx context.Context, ru *run.Run, st *run.Stage, title string, col *attentionCollector) attentionItem {
	runID := ru.ID.String()
	it := attentionStageItem(attentionKindPlanGate, ru, st, title)
	summary, err := s.attentionPlanSummary(ctx, st.ID)
	if err != nil {
		col.degrade(attentionDegradedPlanSummaryUnavailable, runID, "", err.Error())
	}
	it.Context.PlanSummary = summary
	if s.cfg.AuditRepo == nil {
		// No audit store → the plan-review verdicts cannot be read. Report the
		// thinned contribution rather than dropping it silently; the item is
		// still shown with its summary.
		col.degrade(attentionDegradedPlanReviewsUnreadable, runID, "", "audit store unconfigured")
	} else {
		entries, aerr := s.cfg.AuditRepo.ListForRunByCategory(ctx, ru.ID, "plan_reviewed")
		if aerr != nil {
			col.degrade(attentionDegradedPlanReviewsUnreadable, runID, "", aerr.Error())
		}
		sort.SliceStable(entries, func(i, j int) bool { return entries[i].Sequence < entries[j].Sequence })
		for _, e := range entries {
			var p struct {
				ReviewerModel string            `json:"reviewer_model"`
				Persona       string            `json:"persona"`
				Verdict       string            `json:"verdict"`
				Concerns      []json.RawMessage `json:"concerns"`
			}
			if json.Unmarshal(e.Payload, &p) != nil || p.Verdict == "" {
				continue
			}
			it.Context.ReviewVerdicts = append(it.Context.ReviewVerdicts, attentionReviewVerdict{
				ReviewerModel: p.ReviewerModel, Persona: p.Persona, Verdict: p.Verdict, ConcernCount: len(p.Concerns),
			})
		}
	}
	return it
}

// attentionPlanSummary reads the plan stage's newest standard_v1 plan artifact
// summary. An unconfigured artifact store is reported as an error so the
// caller's degraded entry names it.
func (s *Server) attentionPlanSummary(ctx context.Context, stageID uuid.UUID) (string, error) {
	if s.cfg.ArtifactRepo == nil {
		return "", fmt.Errorf("artifact store unconfigured")
	}
	arts, err := s.cfg.ArtifactRepo.ListForStage(ctx, stageID)
	if err != nil {
		return "", err
	}
	var picked *artifact.Artifact
	for _, a := range arts {
		if a.Kind != artifact.KindPlan || a.SchemaVersion == nil || *a.SchemaVersion != "standard_v1" {
			continue
		}
		if picked == nil || a.CreatedAt.After(picked.CreatedAt) {
			picked = a
		}
	}
	if picked == nil {
		return "", nil
	}
	var p plan.Plan
	if err := json.Unmarshal(picked.Content, &p); err != nil {
		return "", fmt.Errorf("plan artifact undecodable: %w", err)
	}
	return p.Summary, nil
}

// acceptanceItem builds the acceptance_disposition item from the newest
// recorded outcome (already known to be an unarbitrated failure). The outcome
// transcript supplies WHICH criteria failed and each one's decision-relevant
// explanation, carried inline as FailedCriteria.
func (s *Server) acceptanceItem(ctx context.Context, ru *run.Run, stages []*run.Stage, title string, col *attentionCollector) attentionItem {
	runID := ru.ID.String()
	it := attentionItem{
		Kind:       attentionKindAcceptanceDisposition,
		RunID:      runID,
		Repo:       ru.Repo,
		Title:      title,
		DetailPath: "/runs/" + runID,
		ID:         runID,
	}
	if acc := acceptanceStageOf(stages); acc != nil {
		it.ID = acc.ID.String()
		it.StageID = acc.ID.String()
		it.DetailPath = "/runs/" + runID + "/stages/" + acc.ID.String()
		// The wait on a disposition began when the acceptance stage ended; the
		// stage is not itself parked.
		it.Since = acc.EndedAt
	}
	// acceptanceGateState just read this outcome successfully. A second read
	// failing here thins the context to nothing (no verdict, no criteria) —
	// which would silently contradict the one-screen-context contract — so it
	// is reported as acceptance_state_unreadable rather than swallowed. The
	// item is still emitted (the gate parked it; the operator must see it).
	out, err := s.latestAcceptanceOutcome(ctx, ru.ID)
	if err != nil {
		col.degrade(attentionDegradedAcceptanceUnreadable, runID, "",
			"acceptance outcome unreadable on re-read; card context thinned: "+err.Error())
		return it
	}
	if out.Recorded {
		failed, skipped := out.CriteriaFailed, out.CriteriaSkipped
		it.Context.Verdict = out.Verdict
		it.Context.CriteriaFailed = &failed
		it.Context.CriteriaSkipped = &skipped
		if out.Transcript != nil {
			for _, c := range out.Transcript.Criteria {
				if c.Outcome != "failed" {
					continue
				}
				fc := attentionFailedCriterion{ID: c.ID}
				if c.FailingRequest != nil {
					fc.Method = c.FailingRequest.Method
					fc.Path = c.FailingRequest.Path
					fc.Status = c.FailingRequest.Status
				}
				it.Context.FailedCriteria = append(it.Context.FailedCriteria, fc)
			}
		}
	}
	return it
}

// attentionCampaignScanStates are the campaign states whose ready human-led
// work is listed: every non-terminal one (attentionCampaignStates). They are
// read in the order a campaign moves through them, so one that moves between
// two reads is seen twice (and listed once), not missed.
var attentionCampaignScanStates = []campaign.State{
	campaign.StatePending, campaign.StateRunning, campaign.StatePaused, campaign.StateAwaitingHuman,
}

// collectCampaignAttention appends one attend_human_led_campaign item per
// visible campaign with work only a person can do. An awaiting_human campaign
// is listed on its persisted state alone; any other non-terminal campaign,
// which still has agent work, is listed when campaign.NextEligible finds a
// ready human-led item in it. Returns false when it already wrote the 503
// repo-filter envelope.
func (s *Server) collectCampaignAttention(ctx context.Context, w http.ResponseWriter, r *http.Request, filter *repoFilter, accountFilter string, col *attentionCollector) bool {
	if s.cfg.CampaignRepo == nil {
		col.degrade(attentionDegradedCampaignStoreUnconfigured, "", "", "")
		return true
	}
	listed := map[uuid.UUID]bool{}
	for _, state := range attentionCampaignScanStates {
		rows, err := s.cfg.CampaignRepo.ListCampaigns(ctx, campaign.ListCampaignsFilter{
			State:     string(state),
			AccountID: accountFilter,
			Limit:     attentionCampaignScanLimit + 1,
		})
		if err != nil {
			col.degrade(attentionDegradedCampaignReadFailed, "", "", fmt.Sprintf("%s campaigns: %v", state, err))
			continue
		}
		if len(rows) > attentionCampaignScanLimit {
			rows = rows[:attentionCampaignScanLimit]
			col.degrade(attentionDegradedCampaignScanTruncated, "", "",
				fmt.Sprintf("more than %d campaigns are %s; only the newest %d were read", attentionCampaignScanLimit, state, attentionCampaignScanLimit))
		}
		for _, c := range rows {
			allowed, ferr := filter.allows(ctx, c.Repo)
			if ferr != nil {
				s.writeRepoFilterUnavailable(w, r)
				return false
			}
			if !allowed || listed[c.ID] {
				continue
			}
			if it, ok := s.campaignAttentionItem(ctx, c, col); ok {
				listed[c.ID] = true
				col.add(it)
			}
		}
	}
	return true
}

// campaignAttentionItem builds the campaign's one item; false when nothing in
// it waits on a person. Unreadable items degrade: an awaiting_human campaign
// keeps its item, any other cannot be told to need one.
func (s *Server) campaignAttentionItem(ctx context.Context, c *campaign.Campaign, col *attentionCollector) (attentionItem, bool) {
	cid := c.ID.String()
	it := attentionItem{
		ID:         cid,
		Kind:       attentionKindAttendHumanLed,
		CampaignID: cid,
		Repo:       c.Repo,
		Title:      attentionCampaignTitle(c),
		DetailPath: "/campaigns/" + cid,
		Context:    attentionContext{EpicRef: c.EpicRef},
	}
	awaitingHuman := c.State == campaign.StateAwaitingHuman
	if awaitingHuman {
		// The last write to a campaign that still has agent work says nothing
		// about when its human-led item became ready, so only this state
		// reports a time.
		updated := c.UpdatedAt
		it.Since = &updated
	}
	items, err := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(ctx, c.ID)
	if err != nil {
		col.degrade(attentionDegradedCampaignItemsUnreadable, "", cid, err.Error())
		return it, awaitingHuman
	}
	elig := campaign.NextEligible(items)
	it.Context.HumanLedRefs = elig.HumanLed
	if len(elig.HumanLed) > 0 {
		it.Context.Detail = attendHumanLedDetail(elig.HumanLed)
		return it, true
	}
	it.Context.Detail = computeCampaignNextAction(c.State, elig).Detail
	return it, awaitingHuman
}

// attentionStageItem is the common shape of an item that IS a parked stage: its
// identity, its link, and the time the stage entered the parked state. That
// time is the stage's own StateEnteredAt or nothing: when the stage started
// working, or was last written, is not when the wait began (#6519).
func attentionStageItem(kind string, ru *run.Run, st *run.Stage, title string) attentionItem {
	return attentionItem{
		ID:         st.ID.String(),
		Kind:       kind,
		RunID:      ru.ID.String(),
		StageID:    st.ID.String(),
		Repo:       ru.Repo,
		Title:      title,
		DetailPath: "/runs/" + ru.ID.String() + "/stages/" + st.ID.String(),
		Since:      st.StateEnteredAt,
	}
}

// clarificationItem builds the clarification item with the questions the agent
// parked on. Unreadable questions degrade visibly and keep the item.
func (s *Server) clarificationItem(ctx context.Context, ru *run.Run, st *run.Stage, title string, col *attentionCollector) attentionItem {
	it := attentionStageItem(attentionKindClarification, ru, st, title)
	if s.cfg.AuditRepo == nil {
		col.degrade(attentionDegradedClarificationUnreadable, it.RunID, "", "audit store unconfigured")
		return it
	}
	questions, err := s.loadParkedQuestions(ctx, ru.ID)
	switch {
	case err != nil:
		col.degrade(attentionDegradedClarificationUnreadable, it.RunID, "", err.Error())
	case len(questions) == 0:
		col.degrade(attentionDegradedClarificationUnreadable, it.RunID, "", "no recorded question for the parked stage")
	}
	for _, q := range questions {
		it.Context.Questions = append(it.Context.Questions, attentionQuestion(q))
	}
	return it
}

// scopeCompletenessItem builds the scope_completeness item from the park the
// stage row carries. A row without a readable park keeps the item and degrades.
func scopeCompletenessItem(ru *run.Run, st *run.Stage, title string, col *attentionCollector) attentionItem {
	it := attentionStageItem(attentionKindScopeCompleteness, ru, st, title)
	park := st.ScopeCompletenessPark
	if park == nil {
		col.degrade(attentionDegradedScopeParkUnreadable, it.RunID, "", "the stage carries no readable scope-completeness park")
		return it
	}
	it.Context.MissingPaths = park.MissingPaths
	it.Context.UnsatisfiedAssertions = park.UnsatisfiedAssertions
	it.Context.BuildRequiredPaths = park.BuildRequiredPaths
	return it
}

// compareAttentionSince orders oldest first. An item with no recorded time
// sorts before every timed one, so an unknown wait is never buried: a stage has
// none only when it parked before the time was recorded at all.
func compareAttentionSince(a, b *time.Time) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	}
	return a.Compare(*b)
}

func attentionRunTitle(ru *run.Run) string {
	if ru.IssueContext != nil && ru.IssueContext.Title != "" {
		return ru.IssueContext.Title
	}
	if ru.TriggerRef != nil && *ru.TriggerRef != "" {
		return *ru.TriggerRef
	}
	return "run " + ru.ID.String()
}

func attentionCampaignTitle(c *campaign.Campaign) string {
	if c.EpicRef != "" {
		return "campaign " + c.EpicRef
	}
	return "campaign " + c.ID.String()
}
