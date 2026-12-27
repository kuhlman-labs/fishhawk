package server

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaigndriver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stallwatch"
)

// GET /v0/work (E40.22 / #6522) lists the pieces of work in progress and what
// merged in the last day. It is a read-only projection of recorded state: it
// writes nothing and adds no gate rule. The contract, the attempt rule and the
// thresholds are in docs/crew.md, "Work list".

const (
	workDefaultLimit = 100
	workMaxLimit     = 200
	// workRunScanLimit bounds the runs scanned before the repository filter.
	workRunScanLimit = 500
	// workShippedScanLimit bounds the merged runs scanned.
	workShippedScanLimit = 200
	workShippedWindow    = 24 * time.Hour
	// workSettledLookback is how long a failed run, or a finished run whose
	// pull request never merged, stays listed: the stall watch's window.
	workSettledLookback = stallwatch.DefaultLookback
)

// Steps and states, mirrored by the OpenAPI WorkItem enums.
const (
	workStepPlan    = "plan"
	workStepBuild   = "build"
	workStepCheck   = "check"
	workStepMerge   = "merge"
	workStepDeploy  = "deploy"
	workStepUnknown = "unknown"

	workStateNotStarted  = "not_started"
	workStateStarting    = "starting"
	workStateMoving      = "moving"
	workStateWaiting     = "waiting"
	workStateNeedsPerson = "needs_person"
	// workStateQuiet is a dispatched or running stage idle for
	// strandedStageIdleThreshold, the threshold reconcile-merge applies.
	workStateQuiet   = "quiet"
	workStateFailed  = "failed"
	workStateUnknown = "unknown"
)

// Degraded reasons, mirrored by the OpenAPI WorkDegraded.reason enum.
const (
	workDegradedShippedReadFailed          = "shipped_read_failed"
	workDegradedChildReadFailed            = "child_read_failed"
	workDegradedAmendmentStoreUnconfigured = "scope_amendment_store_unconfigured"
	workDegradedAmendmentReadFailed        = "scope_amendment_read_failed"
	workDegradedDecisionStoreUnconfigured  = "decision_store_unconfigured"
	workDegradedDecisionReadFailed         = "decision_read_failed"
	workDegradedCampaignStoreUnconfigured  = "campaign_store_unconfigured"
	workDegradedCampaignReadFailed         = "campaign_read_failed"
)

type workListResponse struct {
	Items     []workItem     `json:"items"`
	Shipped   []shippedItem  `json:"shipped"`
	Total     *int           `json:"total,omitempty"`
	Truncated bool           `json:"truncated"`
	Degraded  []workDegraded `json:"degraded"`
	CheckedAt time.Time      `json:"checked_at"`
}

type workItem struct {
	RunID        string     `json:"run_id"`
	CampaignID   string     `json:"campaign_id,omitempty"`
	Repo         string     `json:"repo"`
	Title        string     `json:"title"`
	IssueRef     string     `json:"issue_ref,omitempty"`
	Step         string     `json:"step"`
	StepsDone    int        `json:"steps_done"`
	StepsTotal   int        `json:"steps_total"`
	State        string     `json:"state"`
	StateSince   *time.Time `json:"state_since,omitempty"`
	LastReportAt *time.Time `json:"last_report_at,omitempty"`
	StartedAt    time.Time  `json:"started_at"`
}

type shippedItem struct {
	RunID          string    `json:"run_id"`
	Repo           string    `json:"repo"`
	Title          string    `json:"title"`
	MergedAt       time.Time `json:"merged_at"`
	PullRequestURL string    `json:"pull_request_url,omitempty"`
}

type workDegraded struct {
	Reason string `json:"reason"`
	RunID  string `json:"run_id,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// workInput is everything the derivation of one piece of work reads.
type workInput struct {
	Run      run.WorkRun
	Stages   []run.WorkStage
	Children []workInput
	// Amendments maps a stage to when its oldest pending amendment was filed.
	Amendments map[uuid.UUID]time.Time
	// Marker is the campaign driver's current decision marker on the run.
	Marker *awaitingMarker
}

type workDerived struct {
	Step                  string
	StepsDone, StepsTotal int
	State                 string
	Since, LastReport     *time.Time
}

// workStepOf maps a stage type to its visible step.
func workStepOf(t run.StageType) string {
	switch t {
	case run.StageTypePlan:
		return workStepPlan
	case run.StageTypeImplement:
		return workStepBuild
	case run.StageTypeReview, run.StageTypeAcceptance:
		return workStepCheck
	case run.StageTypeDeploy:
		return workStepDeploy
	default:
		return workStepUnknown
	}
}

// deriveWork projects one run (and, for a decomposed parent, its children)
// onto the contract's step and state. WHO a stage waits on comes from
// classifyCampaignItemAwaiting and its overlay; this function only names the
// result, and adds no gate rule of its own.
func deriveWork(in workInput, now time.Time) workDerived {
	stages := append([]run.WorkStage(nil), in.Stages...)
	sort.SliceStable(stages, func(i, j int) bool { return stages[i].Sequence < stages[j].Sequence })

	d := workDerived{Step: workStepUnknown, State: workStateUnknown}
	mergeStep := in.Run.PullRequestURL != ""
	open := map[string]bool{} // step -> has an unfinished stage
	finished := len(stages) > 0
	begun := false
	var lastEnd *time.Time
	ptrs := make([]*run.Stage, 0, len(stages))
	for i := range stages {
		st := &stages[i]
		ptrs = append(ptrs, &st.Stage)
		done := st.State == run.StageStateSucceeded || st.State == run.StageStateSuperseded
		finished = finished && done
		begun = begun || st.StartedAt != nil || st.DispatchedAt != nil ||
			(st.State != run.StageStatePending && st.State != run.StageStateAwaitingHostDispatch)
		if st.EndedAt != nil && (lastEnd == nil || st.EndedAt.After(*lastEnd)) {
			lastEnd = st.EndedAt
		}
		mergeStep = mergeStep || st.Type == run.StageTypeImplement
		if step := workStepOf(st.Type); step != workStepUnknown {
			open[step] = open[step] || !done
		}
	}
	d.StepsTotal = len(open)
	for _, unfinished := range open {
		if !unfinished {
			d.StepsDone++
		}
	}
	if mergeStep {
		d.StepsTotal++
		if in.Run.Merged {
			d.StepsDone++
		}
	}

	blk := classifyCampaignItemAwaiting(
		&run.Run{ID: in.Run.ID, AutoDispatch: in.Run.AutoDispatch, RunnerKind: in.Run.RunnerKind}, ptrs)
	var active *run.WorkStage
	for i := range stages {
		if stages[i].ID.String() == blk.StageID {
			active = &stages[i]
			break
		}
	}
	if active != nil {
		d.Step = workStepOf(active.Type)
		d.LastReport = workLastReport(active)
	}

	switch in.Run.State {
	case run.StatePending, run.StateRunning, run.StateSucceeded:
	case run.StateFailed:
		d.State = workStateFailed
		if active != nil && active.State == run.StageStateFailed {
			d.Since = active.EndedAt
		}
		return d
	default:
		return d
	}

	if active == nil {
		switch {
		case finished && mergeStep && !in.Run.Merged:
			d.Step, d.State, d.Since = workStepMerge, workStateWaiting, lastEnd
		case len(stages) == 0 && in.Run.State == run.StatePending:
			d.State = workStateNotStarted
		case len(stages) > 0:
			// A cancelled stage, or a run about to settle: name the step it
			// stopped at, claim nothing about its health.
			d.Step = workStepOf(stages[len(stages)-1].Type)
		}
		return d
	}
	blk = overlayCampaignItemAwaiting(blk, true, workPendingAmendments(in, ptrs), func() (*awaitingMarker, error) {
		return currentWorkMarker(in), nil
	})
	// The shared classifier reads any state it does not list as in flight, so
	// the in-flight states are named one by one below: another one matches no
	// case and stays unknown.
	parked := active.StateEnteredAt
	runDecision := blk.Decision != nil && blk.Decision.Gate == campaigndriver.GateRunLevel
	switch {
	case blk.Reason == awaitingReasonStageRetry:
		d.State, d.Since = workStateFailed, active.EndedAt
	case runDecision:
		d.State, d.Since = workStateNeedsPerson, &in.Marker.RecordedAt
	case blk.Reason == awaitingReasonScopeAmendmentPending:
		d.State = workStateNeedsPerson
		if at, ok := in.Amendments[active.ID]; ok {
			d.Since = &at
		}
	case blk.Reason == awaitingReasonGateApproval && active.Type != run.StageTypePlan:
		// The gate parks before its agent reviewers, a fix-up or the merge
		// queue have finished. Telling whose move it is takes reads per run,
		// which GET /v0/attention does; this list claims no person.
		d.State, d.Since = workStateWaiting, parked
	case blk.Reason == awaitingReasonGateApproval, blk.Reason == awaitingReasonDeployApproval,
		blk.Reason == awaitingReasonInput, blk.Reason == awaitingReasonScopeDecision:
		d.State, d.Since = workStateNeedsPerson, parked
	case blk.Reason == awaitingReasonHostDispatch, blk.Reason == awaitingReasonOperatorDispatch:
		// Waiting for a dispatch since the stage entered its state or the one
		// before it ended, whichever is later.
		d.State, d.Since = workStateWaiting, parked
		if !begun {
			d.State = workStateNotStarted
		}
		if parked != nil && lastEnd != nil && lastEnd.After(*parked) {
			d.Since = lastEnd
		}
	case blk.Reason == awaitingReasonChildren:
		d.State, d.Since = workStateWaiting, parked
		foldWorkChildren(&d, in.Children, now)
	case strandedCandidateInFlight(active.State) && now.Sub(strandedLastActivity(&active.Stage)) >= strandedStageIdleThreshold:
		last := strandedLastActivity(&active.Stage)
		d.State, d.Since = workStateQuiet, &last
	case active.State == run.StageStateDispatched:
		d.State, d.Since = workStateStarting, active.DispatchedAt
	case active.State == run.StageStateAwaitingDeployment:
		d.State, d.Since = workStateMoving, parked
	case active.State == run.StageStateRunning:
		d.State = workStateMoving
		// started_at is stamped once and survives a re-dispatch, so one older
		// than the current dispatch is an earlier attempt's.
		if active.StartedAt != nil && (active.DispatchedAt == nil || !active.StartedAt.Before(*active.DispatchedAt)) {
			d.Since = active.StartedAt
		}
	}
	return d
}

// workLastReport is the current attempt's newest heartbeat: one older than
// the current dispatch belongs to an earlier attempt
// (run.ListDispatchedStageLiveness applies the same rule).
func workLastReport(st *run.WorkStage) *time.Time {
	if st.LastReportAt == nil || (st.DispatchedAt != nil && st.LastReportAt.Before(*st.DispatchedAt)) {
		return nil
	}
	return st.LastReportAt
}

// currentWorkMarker is the run's decision marker while it still describes the
// run. The campaign driver clears a marker only when it next acts, so one can
// outlive its cause: it is dropped once a stage of the run or of one of its
// children is dispatched or running, or changed state after it was recorded.
// The marker is on the process clock and the stages on the database's; skew
// matters only for a change within that skew of the marker.
func currentWorkMarker(in workInput) *awaitingMarker {
	if in.Marker == nil || workMovedSince(in, in.Marker.RecordedAt) {
		return nil
	}
	return in.Marker
}

func workMovedSince(in workInput, at time.Time) bool {
	for i := range in.Stages {
		st := &in.Stages[i]
		if strandedCandidateInFlight(st.State) {
			return true
		}
		// The other two cover a stage with no recorded entry time.
		for _, t := range []*time.Time{st.StateEnteredAt, st.EndedAt, st.DispatchedAt} {
			if t != nil && t.After(at) {
				return true
			}
		}
	}
	for _, c := range in.Children {
		if workMovedSince(c, at) {
			return true
		}
	}
	return false
}

// workPendingAmendments shapes the run's pending amendments for the shared
// overlay, which reads ItemRunID and DecisionLive only.
func workPendingAmendments(in workInput, stages []*run.Stage) *campaignPendingAmendmentsPayload {
	out := &campaignPendingAmendmentsPayload{}
	for _, st := range stages {
		if _, ok := in.Amendments[st.ID]; ok {
			out.Items = append(out.Items, campaignPendingAmendmentPayload{
				ItemRunID: in.Run.ID.String(), DecisionLive: !st.State.IsSettled(),
			})
		}
	}
	return out
}

// workChildRank orders the child states a waiting parent shows instead of
// waiting. A state not listed leaves the parent waiting.
var workChildRank = map[string]int{
	workStateNeedsPerson: 4,
	workStateFailed:      3,
	workStateQuiet:       2,
	workStateUnknown:     1,
}

// foldWorkChildren shows the most pressing child state on a parent that waits
// for its children, and the newest child heartbeat. Only the newest run of a
// slice counts, and a finished or cancelled child presses for nothing.
func foldWorkChildren(d *workDerived, children []workInput, now time.Time) {
	newest := map[int]time.Time{}
	for _, c := range children {
		if i := c.Run.SliceIndex; i != nil && c.Run.CreatedAt.After(newest[*i]) {
			newest[*i] = c.Run.CreatedAt
		}
	}
	rank := 0
	for _, c := range children {
		if i := c.Run.SliceIndex; i != nil && c.Run.CreatedAt.Before(newest[*i]) {
			continue
		}
		if c.Run.State == run.StateSucceeded || c.Run.State == run.StateCancelled {
			continue
		}
		cd := deriveWork(c, now)
		if cd.LastReport != nil && (d.LastReport == nil || cd.LastReport.After(*d.LastReport)) {
			d.LastReport = cd.LastReport
		}
		r := workChildRank[cd.State]
		if r > rank || (r > 0 && r == rank && cd.Since != nil && (d.Since == nil || cd.Since.Before(*d.Since))) {
			rank = r
			d.State, d.Since = cd.State, cd.Since
		}
	}
}

// workCollector accumulates the degraded reasons of one request.
type workCollector struct {
	s        *Server
	degraded []workDegraded
}

func (c *workCollector) degrade(reason, detail string, err error) {
	c.degraded = append(c.degraded, workDegraded{Reason: reason, Detail: detail})
	if err != nil {
		c.s.cfg.Logger.Warn("work list: read failed; the list is incomplete", "reason", reason, "error", err.Error())
	}
}

// handleListWork implements GET /v0/work.
//
// Auth and narrowing are GET /v0/attention's: the read scope of the gate view,
// the caller's account on every scan, and the repository filter on every row.
// A filter fault fails the WHOLE request closed (503), never a partial page.
func (s *Server) handleListWork(w http.ResponseWriter, r *http.Request) {
	if !s.requireWriteScope(w, r, scopeGateViewRead) {
		return
	}
	if s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "run_repo_unconfigured",
			"work endpoint requires a configured run repository", nil)
		return
	}
	reader, ok := s.cfg.RunRepo.(run.WorkReader)
	if !ok {
		s.writeError(w, r, http.StatusServiceUnavailable, "work_list_unsupported",
			"the configured run repository does not support the work list reads", nil)
		return
	}
	limit, err := parseLimit(r.URL.Query().Get("limit"), workDefaultLimit, workMaxLimit)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			err.Error(), map[string]any{"field": "limit"})
		return
	}
	ctx := r.Context()
	now := s.nowFunc().UTC()
	accountID := IdentityFrom(ctx).AccountID
	col := &workCollector{s: s, degraded: []workDegraded{}}
	resp := workListResponse{Items: []workItem{}, Shipped: []shippedItem{}, CheckedAt: now}

	// One row past the cap makes a bite observable without a COUNT.
	runs, err := reader.ListWorkRuns(ctx, run.WorkRunsFilter{
		AccountID: accountID, SettledAfter: now.Add(-workSettledLookback),
		ClosedCategory: CategoryPRClosedWithoutMerge, Limit: workRunScanLimit + 1,
	})
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error", "list work failed", nil)
		s.cfg.Logger.Error("work list: run read failed", "error", err.Error())
		return
	}
	if len(runs) > workRunScanLimit {
		runs = runs[:workRunScanLimit]
		resp.Truncated = true
	}
	shipped, shippedCut, err := reader.ListShippedWork(ctx, run.ShippedWorkFilter{
		AccountID: accountID, Since: now.Add(-workShippedWindow), Limit: workShippedScanLimit,
	})
	if err != nil {
		col.degrade(workDegradedShippedReadFailed, "Recently merged work could not be read.", err)
		shipped = nil
	}
	resp.Truncated = resp.Truncated || shippedCut

	filter, ok := s.requestRepoFilter(w, r)
	if !ok {
		return
	}
	visible := make([]run.WorkRun, 0, len(runs))
	listed := make(map[uuid.UUID]bool, len(runs))
	for _, ru := range runs {
		allowed, ferr := filter.allows(ctx, ru.Repo)
		if ferr != nil {
			s.writeRepoFilterUnavailable(w, r)
			return
		}
		if allowed {
			visible = append(visible, ru)
			listed[ru.ID] = true
		}
	}
	merged := make([]run.ShippedWork, 0, len(shipped))
	for _, sh := range shipped {
		allowed, ferr := filter.allows(ctx, sh.Repo)
		if ferr != nil {
			s.writeRepoFilterUnavailable(w, r)
			return
		}
		// A merged run still deploying is listed under items, once.
		if allowed && !listed[sh.ID] {
			merged = append(merged, sh)
		}
	}
	merged = dedupeShippedWork(merged)
	if len(merged) > limit {
		merged = merged[:limit]
		resp.Truncated = true
	}
	for _, sh := range merged {
		resp.Shipped = append(resp.Shipped, shippedItem{
			RunID: sh.ID.String(), Repo: sh.Repo, Title: workTitle(sh.ID, sh.IssueTitle, sh.TriggerRef),
			MergedAt: sh.MergedAt.UTC(), PullRequestURL: sh.PullRequestURL,
		})
	}

	sort.SliceStable(visible, func(i, j int) bool {
		if !visible[i].CreatedAt.Equal(visible[j].CreatedAt) {
			return visible[i].CreatedAt.Before(visible[j].CreatedAt)
		}
		return visible[i].ID.String() < visible[j].ID.String()
	})
	if len(visible) > limit {
		visible = visible[:limit]
		resp.Truncated = true
	}

	inputs, err := s.loadWorkInputs(ctx, reader, accountID, visible, col)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error", "list work failed", nil)
		s.cfg.Logger.Error("work list: stage read failed", "error", err.Error())
		return
	}
	campaigns := s.loadWorkCampaigns(ctx, visible, col)
	for _, in := range inputs {
		d := deriveWork(in, now)
		it := workItem{
			RunID: in.Run.ID.String(), Repo: in.Run.Repo,
			Title: workTitle(in.Run.ID, in.Run.IssueTitle, in.Run.TriggerRef),
			Step:  d.Step, StepsDone: d.StepsDone, StepsTotal: d.StepsTotal, State: d.State,
			StateSince: workUTC(d.Since), LastReportAt: workUTC(d.LastReport), StartedAt: in.Run.CreatedAt.UTC(),
		}
		if strings.HasPrefix(in.Run.TriggerRef, "issue:") {
			it.IssueRef = in.Run.TriggerRef
		}
		// A campaign the caller could not list is not named.
		if link, found := campaigns[in.Run.ID]; found && (accountID == "" || link.AccountID == "" || link.AccountID == accountID) {
			allowed, ferr := filter.allows(ctx, link.Repo)
			if ferr != nil {
				s.writeRepoFilterUnavailable(w, r)
				return
			}
			if allowed {
				it.CampaignID = link.CampaignID.String()
			}
		}
		resp.Items = append(resp.Items, it)
	}
	resp.Degraded = col.degraded
	if !resp.Truncated && len(resp.Degraded) == 0 {
		total := len(resp.Items) + len(resp.Shipped)
		resp.Total = &total
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// loadWorkInputs batch-reads everything deriveWork needs for runs: one query
// per source, whatever the number of runs. Only the stage read is required;
// every other failure degrades by name.
func (s *Server) loadWorkInputs(ctx context.Context, reader run.WorkReader, accountID string, runs []run.WorkRun, col *workCollector) ([]workInput, error) {
	ids := make([]uuid.UUID, 0, len(runs))
	repos := make(map[uuid.UUID]string, len(runs))
	for _, ru := range runs {
		ids = append(ids, ru.ID)
		repos[ru.ID] = ru.Repo
	}
	children, err := reader.ListWorkChildren(ctx, accountID, ids)
	if err != nil {
		col.degrade(workDegradedChildReadFailed, "The parts of split work could not be read; a parent may need attention that is not shown.", err)
		children = nil
	}
	all := append([]uuid.UUID(nil), ids...)
	byParent := map[uuid.UUID][]run.WorkRun{}
	for _, c := range children {
		// The parent's repository is the one the filter admitted.
		if c.DecomposedFrom == nil || c.Repo != repos[*c.DecomposedFrom] {
			continue
		}
		byParent[*c.DecomposedFrom] = append(byParent[*c.DecomposedFrom], c)
		all = append(all, c.ID)
	}
	stages, err := reader.ListWorkStages(ctx, all)
	if err != nil {
		return nil, err
	}
	amendments := s.loadWorkAmendments(ctx, all, col)
	markers := s.loadWorkMarkers(ctx, all, col)

	build := func(ru run.WorkRun) workInput {
		in := workInput{Run: ru, Stages: stages[ru.ID], Amendments: amendments, Marker: markers[ru.ID]}
		return in
	}
	out := make([]workInput, 0, len(runs))
	for _, ru := range runs {
		in := build(ru)
		for _, c := range byParent[ru.ID] {
			in.Children = append(in.Children, build(c))
		}
		out = append(out, in)
	}
	return out, nil
}

func (s *Server) loadWorkAmendments(ctx context.Context, ids []uuid.UUID, col *workCollector) map[uuid.UUID]time.Time {
	reader, ok := s.cfg.ScopeAmendmentRepo.(scopeamendment.PendingForRunsReader)
	if !ok {
		col.degrade(workDegradedAmendmentStoreUnconfigured, "Pending scope requests are not available on this server.", nil)
		return nil
	}
	pending, err := reader.PendingForRuns(ctx, ids)
	if err != nil {
		col.degrade(workDegradedAmendmentReadFailed, "Pending scope requests could not be read; work may need a person without saying so.", err)
		return nil
	}
	out := make(map[uuid.UUID]time.Time, len(pending))
	for _, p := range pending {
		if at, seen := out[p.StageID]; !seen || p.RequestedAt.Before(at) {
			out[p.StageID] = p.RequestedAt
		}
	}
	return out
}

func (s *Server) loadWorkMarkers(ctx context.Context, ids []uuid.UUID, col *workCollector) map[uuid.UUID]*awaitingMarker {
	reader, ok := s.cfg.AuditRepo.(audit.NewestForRunsReader)
	if !ok {
		col.degrade(workDegradedDecisionStoreUnconfigured, "Campaign decisions are not available on this server.", nil)
		return nil
	}
	entries, err := reader.NewestForRuns(ctx, ids,
		[]string{campaigndriver.CategoryCampaignGateDecisionRequired, campaigndriver.CategoryCampaignGateDecisionCleared})
	if err != nil {
		col.degrade(workDegradedDecisionReadFailed, "Campaign decisions could not be read; work may need a person without saying so.", err)
		return nil
	}
	required, cleared := map[uuid.UUID][]*audit.Entry{}, map[uuid.UUID][]*audit.Entry{}
	for _, e := range entries {
		if e.RunID == nil {
			continue
		}
		if e.Category == campaigndriver.CategoryCampaignGateDecisionRequired {
			required[*e.RunID] = append(required[*e.RunID], e)
		} else {
			cleared[*e.RunID] = append(cleared[*e.RunID], e)
		}
	}
	out := make(map[uuid.UUID]*awaitingMarker, len(required))
	for id, rows := range required {
		out[id] = currentAwaitingMarker(rows, cleared[id])
	}
	return out
}

func (s *Server) loadWorkCampaigns(ctx context.Context, runs []run.WorkRun, col *workCollector) map[uuid.UUID]campaign.RunCampaign {
	reader, ok := s.cfg.CampaignRepo.(campaign.RunCampaignsReader)
	if !ok {
		col.degrade(workDegradedCampaignStoreUnconfigured, "Campaign links are not available on this server.", nil)
		return nil
	}
	ids := make([]uuid.UUID, 0, len(runs))
	for _, ru := range runs {
		ids = append(ids, ru.ID)
	}
	links, err := reader.CampaignsForRuns(ctx, ids)
	if err != nil {
		col.degrade(workDegradedCampaignReadFailed, "Campaign links could not be read.", err)
		return nil
	}
	return links
}

// dedupeShippedWork keeps one row per merged pull request, the newest run's,
// and sorts newest merge first. A row with no pull request URL stands alone.
func dedupeShippedWork(in []run.ShippedWork) []run.ShippedWork {
	sort.SliceStable(in, func(i, j int) bool { return in[i].CreatedAt.After(in[j].CreatedAt) })
	seen := map[string]bool{}
	out := make([]run.ShippedWork, 0, len(in))
	for _, sh := range in {
		if sh.PullRequestURL != "" {
			key := sh.Repo + " " + sh.PullRequestURL
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		out = append(out, sh)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].MergedAt.Equal(out[j].MergedAt) {
			return out[i].MergedAt.After(out[j].MergedAt)
		}
		return out[i].ID.String() < out[j].ID.String()
	})
	return out
}

// workTitle follows attentionRunTitle on the narrow row; it is never empty.
func workTitle(id uuid.UUID, issueTitle, triggerRef string) string {
	switch {
	case issueTitle != "":
		return issueTitle
	case triggerRef != "":
		return triggerRef
	default:
		return "run " + id.String()
	}
}

func workUTC(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
