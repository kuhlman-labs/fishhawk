package server

// watch_status.go is the ADR-151 D3 watch status read (#5712):
// GET /v0/repos/{owner}/{name}/watch-status. One response composes the
// repository's running and paused campaigns, live runs and their stages,
// concurrency groups, host-dispatcher heartbeats, the merge queue, pending
// scope amendments and the stranded / dispatcher-blocked stages, so a watch
// seat polls one route instead of fanning out over every source route.
//
// NO-WRITE CONTRACT. The read is side-effect free: it never reconciles,
// refreshes, releases, transitions, pumps or appends. In particular it MUST
// NOT call reconcileCampaignItemsOnRead, refreshCampaignDependenciesForStatus,
// releaseCampaignHoldIfDue or campaignDispatchHoldForStatus (the campaign
// status read's write-on-read helpers), resolveRunDispatchHold or
// campaignItemAwaitingForStatus (the run dispatch hold's write-capable
// until_merged backstop, #4762: every hold here is projectRunDispatchHold),
// nor any merge-queue pump, stage or run transition, or audit-append method. The campaign hotfix hold is read
// through CampaignRepo.GetDispatchHold directly, so a DUE hold is reported,
// never released. TestWatchStatus_WritesNothing pins this.
//
// Visibility. Every listed row (campaign, item's linked run, live run, queue
// entry, amendment, heartbeat) passes watchRowVisible(caller, row account),
// enforceAccount's ownership predicate, and is dropped otherwise: the list
// queries treat an empty AccountID filter as no constraint, so an untenanted
// caller would otherwise read every tenant's rows. For a watch seat (#5845)
// every run and campaign row needs an EXACT account match
// (watchComposer.accountVisible), so an untenanted row is not the seat's. Every referenced run
// (linked run, pause-reason run, amendment lineage, queue entry) in ANOTHER
// repository also passes the request's repoFilter, the repository-visibility
// half of requireRunAccount readAccess (runRowVisible); a filter fault fails
// closed and names repository_visibility. Every run dispatch hold
// (runs[].dispatch_hold, items[].awaiting.dispatch_hold) is rendered through
// forViewer(runRowVisible): an inherited hold whose held ancestor fails that
// predicate is exactly {held, inherited} (E116.46 / #6198); plan_gate keeps
// the unredacted hold for its presence decision only, and every
// dispatch_hold_until_merged unavailable entry is derived from the projected
// hold. The stranded since folds an ancestor's run_dispatch_hold_cleared
// rows only when runRowVisible admits that ancestor (latestHoldClear, #6201),
// so a hidden ancestor's clear time neither renders nor moves since. Every
// concurrency block
// passes watchRedactConcurrency, so a holder outside this repository's
// visible live runs is a count, never an id.
//
// Watch seat (#5845, ADR-151 D1/D3). A watch/<repository> token reads its own
// repository only: watchReadRepoFilter admits exactly the seat's repository,
// so a referenced run elsewhere is omitted like any invisible run. Account-
// and host-wide state is withheld and named in `unavailable` with reason
// withheld: host_dispatchers (and the events snapshots.runners and
// snapshots.dispatchers derived from it), awaiting.host_dispatcher
// daily_cap / spawns_today / last_heartbeat_at / budget_source, and limit,
// position and other_holders of host-scoped concurrency groups. The seat's
// own stages keep their dispatcher state and cause (stranded and
// dispatcher-blocked stages, the awaiting block's state and refusal fields).
//
// Degrade. A nil CampaignRepo or RunRepo answers 503 watch_status_unconfigured
// before composition. The campaign and run list reads fail the request (500).
// Every other failed or unwired input is named in `unavailable` (read_failed or
// unconfigured) and its derived section is OMITTED, never rendered empty. The
// one exception is cross_campaign_overlap (watch_status_overlap.go): a nil
// ArtifactRepo, AuditRepo or ScopeAmendmentRepo is named in `unavailable`
// (source cross_campaign_overlap, unconfigured) and the section is still
// rendered with EVERY scanned run in unknown (scope_unresolved), never clear; a
// failed concurrency, heartbeat, dispatch-hold or live-run stage read therefore
// never yields a stranded stage (a failed stage read also omits
// concurrency_groups), and a failed concurrency read never yields a
// verify_not_dispatched phase. One failed base view omits merge_queue whole.
//
// Containment. Every untrusted text field is returned inside a watch text
// envelope (watchUntrustedFieldPaths, watch_containment.go).
//
// The section projections are pure and live in watch_status_sections.go.

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/dispatcherheartbeat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/firstofficer"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// scopeWatchStatusRuns and scopeWatchStatusAudit are the read's two required
// token scopes: it names runs and stages (read:runs) and the decision sources
// and other runs' amendments (read:audit, scopeGateViewRead).
const (
	scopeWatchStatusRuns  = "read:runs"
	scopeWatchStatusAudit = scopeGateViewRead
)

// watchStatusCampaignLimit and watchStatusRunLimit bound each list read; a
// list that fills its bound sets campaigns_truncated / runs_truncated. The
// bound applies BEFORE the visibility filter (an untenanted caller's list
// query has no account constraint), so other accounts' rows can fill it.
const (
	watchStatusCampaignLimit = 50
	watchStatusRunLimit      = 100
)

// watchStatusNow is the read's clock; a test seam.
var watchStatusNow = func() time.Time { return time.Now().UTC() }

// watchStatusResponse is the GET watch-status body. A pointer section is
// omitted when its source is unavailable (named in Unavailable).
type watchStatusResponse struct {
	Repo               string                       `json:"repo"`
	GeneratedAt        time.Time                    `json:"generated_at"`
	Campaigns          []watchCampaign              `json:"campaigns"`
	CampaignsTruncated bool                         `json:"campaigns_truncated"`
	Runs               []watchRun                   `json:"runs"`
	RunsTruncated      bool                         `json:"runs_truncated"`
	ConcurrencyGroups  *[]watchConcurrencyGroup     `json:"concurrency_groups,omitempty"`
	HostDispatchers    *[]watchHostDispatcher       `json:"host_dispatchers,omitempty"`
	MergeQueue         *[]watchQueueBase            `json:"merge_queue,omitempty"`
	PendingAmendments  *[]watchPendingAmendmentView `json:"pending_amendments,omitempty"`
	// CrossCampaignOverlap is the cross-campaign overlap section
	// (watch_status_overlap.go).
	CrossCampaignOverlap *watchClearanceStatusSection `json:"cross_campaign_overlap,omitempty"`
	*watchStrandedSection
	Unavailable []watchUnavailable `json:"unavailable"`
}

// watchCampaign is one running or paused campaign. Items and Rollup are
// omitted when the item read failed; DispatchHold is the hotfix hold, absent
// with none.
type watchCampaign struct {
	Campaign          campaignResponse                  `json:"campaign"`
	Items             *[]watchCampaignItem              `json:"items,omitempty"`
	Rollup            *campaignRollupPayload            `json:"rollup,omitempty"`
	DispatchHold      *dispatchHoldPayload              `json:"dispatch_hold,omitempty"`
	PendingAmendments *campaignPendingAmendmentsPayload `json:"pending_amendments,omitempty"`
}

// watchCampaignItem is a campaign item with its plan_gate signal.
type watchCampaignItem struct {
	campaignItemResponse
	PlanGate *watchPlanGate `json:"plan_gate,omitempty"`
}

// watchRun is one visible live run of the repository.
type watchRun struct {
	RunID        uuid.UUID               `json:"run_id"`
	WorkflowID   string                  `json:"workflow_id"`
	State        string                  `json:"state"`
	RunnerKind   string                  `json:"runner_kind"`
	AutoDispatch bool                    `json:"auto_dispatch"`
	CreatedAt    time.Time               `json:"created_at"`
	UpdatedAt    time.Time               `json:"updated_at"`
	Stages       *[]watchStage           `json:"stages,omitempty"`
	DispatchHold *runDispatchHoldPayload `json:"dispatch_hold,omitempty"`
}

// watchStage is one stage of a live run with its redacted concurrency block.
type watchStage struct {
	ID          uuid.UUID              `json:"id"`
	Type        string                 `json:"type"`
	State       string                 `json:"state"`
	Sequence    int                    `json:"sequence"`
	UpdatedAt   time.Time              `json:"updated_at"`
	Concurrency *watchStageConcurrency `json:"concurrency,omitempty"`
}

// handleGetWatchStatus implements GET /v0/repos/{owner}/{name}/watch-status.
// authorizeWatchRead decides every refusal before any store read; the
// resolved repoFilter is kept for the composer, which applies it to every
// referenced run in another repository.
func (s *Server) handleGetWatchStatus(w http.ResponseWriter, r *http.Request) {
	sc, ok := s.authorizeWatchRead(w, r)
	if !ok {
		return
	}
	if s.cfg.CampaignRepo == nil || s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "watch_status_unconfigured",
			"the watch status read requires configured campaign and run repositories", nil)
		return
	}
	resp, err := s.composeWatchStatus(r.Context(), sc)
	if err != nil {
		s.cfg.Logger.Warn("watch status read failed", "repo", sc.repo, "error", err.Error())
		s.writeError(w, r, http.StatusInternalServerError, "internal_error", "read the watch status failed", nil)
		return
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// authorizeWatchRead is the watch reads' shared authorization prologue (the
// watch status read and the ADR-151 D3 watch events read), each refusal
// written before any store read: anonymous 401 authentication_required; a
// run-bound token 403 run_token_forbidden; a host-dispatcher subject or a
// first-officer seat 403 watch_status_subject_forbidden (the middleware route
// allow-list refuses the dispatcher first, so that arm is defense in depth);
// a token missing read:runs, then read:audit, 403 insufficient_scope naming
// it; a non-UUID account 500; a repository the caller cannot see 403
// repo_forbidden. A watch seat (watch/<repository>, #5845) sees exactly its
// own repository (watchReadRepoFilter): another repository, or a watch
// subject with no seat on the request, is that same 403 repo_forbidden (the
// REST fence refuses another repository first, watch_repository_mismatch, so
// this is defense in depth). ok is false once a refusal is written; otherwise
// it returns the read's scope.
func (s *Server) authorizeWatchRead(w http.ResponseWriter, r *http.Request) (sc watchReadScope, ok bool) {
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "authentication_required", "an authenticated token is required", nil)
		return watchReadScope{}, false
	}
	if isRunBoundSubject(id.Subject) {
		s.writeError(w, r, http.StatusForbidden, "run_token_forbidden",
			"a run-bound agent token may not read the watch status; it names other runs, holds and amendments", nil)
		return watchReadScope{}, false
	}
	if watchStatusSubjectRestricted(id.Subject) {
		s.writeError(w, r, http.StatusForbidden, "watch_status_subject_forbidden",
			"a host-dispatcher or first-officer seat subject may not read the watch status; use an operator token", nil)
		return watchReadScope{}, false
	}
	if !s.requireWriteScope(w, r, scopeWatchStatusRuns) || !s.requireWriteScope(w, r, scopeWatchStatusAudit) {
		return watchReadScope{}, false
	}
	if _, ok := s.callerAccountUUID(w, r); !ok {
		return watchReadScope{}, false
	}
	repo := r.PathValue("owner") + "/" + r.PathValue("name")
	filter, ok := s.watchReadRepoFilter(w, r, id)
	if !ok || !s.repoVisibleOr403(w, r, filter, repo) {
		return watchReadScope{}, false
	}
	return watchReadScope{caller: id.AccountID, repo: repo, filter: filter, seat: watchseat.IsSubject(id.Subject)}, true
}

// watchReadScope is one authorized watch read: the caller's account, the
// requested owner/name, the repository-visibility filter every referenced run
// in another repository passes, and whether the caller is a watch seat (the
// exact account match and the withheld sections apply).
type watchReadScope struct {
	caller, repo string
	filter       *repoFilter
	seat         bool
}

// watchReadRepoFilter is the watch reads' repository-visibility filter. A
// non-watch subject keeps requestRepoFilter (nil for a bearer token: its
// filter admits every repository). A watch subject is confined to its seat's
// repository: with no seat on the request it denies every repository (fail
// closed), otherwise it admits exactly seat.Repository, byte-exact.
func (s *Server) watchReadRepoFilter(w http.ResponseWriter, r *http.Request, id Identity) (*repoFilter, bool) {
	if !watchseat.IsSubject(id.Subject) {
		return s.requestRepoFilter(w, r)
	}
	seat, ok := watchSeatFrom(r.Context())
	if !ok {
		return &repoFilter{denyAll: true, logger: s.cfg.Logger}, true
	}
	return &repoFilter{vis: watchSeatRepoVisibility{repository: seat.Repository}, decided: map[string]bool{}}, true
}

// watchSeatRepoVisibility is a watch seat's repository visibility: its own
// repository and nothing else. It is never keyed by forge subject, and no
// providers resolver is set, so the comparison alone decides.
type watchSeatRepoVisibility struct{ repository string }

func (v watchSeatRepoVisibility) Visible(_ context.Context, _, _, repo string) (bool, error) {
	return repo == v.repository, nil
}

func (watchSeatRepoVisibility) InvalidateSubject(context.Context, string, string) error { return nil }

// watchStatusSubjectRestricted is the in-handler subject refusal: a
// host-dispatcher subject or a first-officer seat.
func watchStatusSubjectRestricted(subject string) bool {
	return hostdispatcher.IsSubject(subject) || firstofficer.IsSeatSubject(subject)
}

// watchComposer carries one read's shared state.
type watchComposer struct {
	s   *Server
	ctx context.Context
	// lineage is the request's run-lineage viewer on runRowVisible (built
	// on first use by lineageAdmits; E116.48 / #6201): hold setters and
	// amendment reasons are projected through it.
	lineage *runLineageViewer
	caller  string
	repo    string
	// filter is the request's repository-visibility filter (nil when
	// filtering does not apply: allows then admits every repository).
	filter *repoFilter
	// seat marks a watch seat's read (#5845): rows need an exact account
	// match (accountVisible) and account-scoped host state is withheld.
	seat bool
	now  time.Time
	// runs and stages cache every read (visible or not).
	runs   map[uuid.UUID]*run.Run
	stages map[uuid.UUID][]*run.Stage
	// local is the set of this repository's visible live run ids.
	local    map[uuid.UUID]bool
	loader   hostDispatcherHeartbeatLoader
	unavail  []watchUnavailable
	unavSeen map[watchUnavailable]bool
}

func (c *watchComposer) addUnavailable(u watchUnavailable) {
	if c.unavSeen[u] {
		return
	}
	c.unavSeen[u] = true
	c.unavail = append(c.unavail, u)
}

// getRun reads a run once per call.
func (c *watchComposer) getRun(id uuid.UUID) (*run.Run, error) {
	if r, ok := c.runs[id]; ok {
		return r, nil
	}
	r, err := c.s.cfg.RunRepo.GetRun(c.ctx, id)
	if err != nil {
		return nil, err
	}
	c.runs[id] = r
	return r, nil
}

// runVisible reads id and applies runRowVisible; a read error is returned.
func (c *watchComposer) runVisible(id uuid.UUID) (bool, error) {
	r, err := c.getRun(id)
	if err != nil {
		return false, err
	}
	return c.runRowVisible(r), nil
}

// lineageViewer returns the request's lineage viewer, built once on
// runRowVisible.
func (c *watchComposer) lineageViewer() *runLineageViewer {
	if c.lineage == nil {
		c.lineage = c.s.newRunLineageViewerWith(c.ctx, c.runRowVisibleErr)
	}
	return c.lineage
}

// lineageAdmits is the watch read's lineage predicate for hold setters
// (D108 R1): the same answer GET run gives this caller for a lineage root.
func (c *watchComposer) lineageAdmits(id uuid.UUID) bool { return c.lineageViewer().admits(id) }

// runRowVisible is requireRunAccount readAccess for a referenced run:
// enforceAccount's ownership predicate (watchRowVisible) and, for a run in
// another repository, the same repoFilter decision the handler applied to the
// requested repository. A filter fault fails closed: the run is not visible
// and repository_visibility is named read_failed (without the run or its
// repository, either of which would name a row the caller may not see).
func (c *watchComposer) runRowVisible(r *run.Run) bool {
	ok, err := c.runRowVisibleErr(r)
	return ok && err == nil
}

// runRowVisibleErr is runRowVisible reporting a repository-visibility store
// error instead of collapsing it to hidden: the lineage viewer classifies it
// unverifiable (E116.48 / #6201, D108 F2).
func (c *watchComposer) runRowVisibleErr(r *run.Run) (bool, error) {
	if !c.accountVisible(r.AccountID) {
		return false, nil
	}
	if r.Repo == c.repo {
		return true, nil
	}
	ok, err := c.filter.allows(c.ctx, r.Repo)
	if err != nil {
		c.addUnavailable(watchUnavailable{Source: watchSourceRepositoryVisibility, Reason: watchReasonReadFailed,
			Detail: "a referenced run's repository visibility could not be resolved; its data is omitted"})
		return false, err
	}
	return ok, nil
}

// accountVisible is the row-ownership predicate for a run or campaign row:
// for a watch seat an EXACT account match (an untenanted row is not the
// seat's, as fenceWatchRun decides), for every other caller watchRowVisible.
func (c *watchComposer) accountVisible(row string) bool {
	if c.seat {
		return row == c.caller
	}
	return watchRowVisible(c.caller, row)
}

// listStages reads a run's stages once per call.
func (c *watchComposer) listStages(id uuid.UUID) ([]*run.Stage, error) {
	if st, ok := c.stages[id]; ok {
		return st, nil
	}
	st, err := c.s.cfg.RunRepo.ListStagesForRun(c.ctx, id)
	if err != nil {
		return nil, err
	}
	c.stages[id] = st
	return st, nil
}

// composeWatchStatus reads every source; only the campaign and run list reads
// return an error. The result is contained (containWatchStatus,
// watch_containment.go) just before it returns, so every consumer (the REST
// read, the MCP mirror and the watch events snapshots) gets enveloped
// untrusted text.
func (s *Server) composeWatchStatus(ctx context.Context, sc watchReadScope) (*watchStatusResponse, error) {
	caller, repo := sc.caller, sc.repo
	c := &watchComposer{
		s: s, ctx: ctx, caller: caller, repo: repo, filter: sc.filter, seat: sc.seat, now: watchStatusNow(),
		runs: map[uuid.UUID]*run.Run{}, stages: map[uuid.UUID][]*run.Stage{}, local: map[uuid.UUID]bool{},
		loader: s.hostDispatcherHeartbeatLoaderForStatus(ctx), unavSeen: map[watchUnavailable]bool{},
	}
	resp := &watchStatusResponse{Repo: repo, GeneratedAt: c.now, Campaigns: []watchCampaign{}, Runs: []watchRun{}}

	// (3) Live runs first: they define the local set every redaction and
	// refusal filter uses.
	live, truncated, err := c.listLiveRuns()
	if err != nil {
		return nil, err
	}
	resp.RunsTruncated = truncated
	for _, r := range live {
		c.local[r.ID] = true
	}

	// (1)-(2) Campaigns and their items.
	camps, truncated, err := c.listCampaigns()
	if err != nil {
		return nil, err
	}
	resp.CampaignsTruncated = truncated
	for _, cp := range camps {
		resp.Campaigns = append(resp.Campaigns, c.composeCampaign(cp))
	}

	// Per live run: stages, dispatch hold, latest hold clear.
	type liveState struct {
		run       *run.Run
		stages    []*run.Stage
		stagesOK  bool
		hold      *runDispatchHoldPayload
		holdClear time.Time
	}
	states := make([]*liveState, 0, len(live))
	var strandedFailed []watchUnavailable
	failHold := func(u watchUnavailable) {
		c.addUnavailable(u)
		strandedFailed = append(strandedFailed, u)
	}
	// A live run whose stages could not be read was never evaluated, so the
	// stranded lists and concurrency_groups (built from every live run's
	// stages) are omitted rather than rendered without it.
	stagesFailed := false
	for _, r := range live {
		ls := &liveState{run: r}
		if st, err := c.listStages(r.ID); err != nil {
			failHold(watchUnavailable{Source: watchSourceRunStages, Reason: watchReasonReadFailed, RunID: r.ID.String()})
			stagesFailed = true
		} else {
			ls.stages, ls.stagesOK = st, true
		}
		if s.cfg.AuditRepo == nil {
			failHold(watchUnavailableFor(watchSourceDispatchHold, errWatchSourceUnconfigured))
		} else {
			// The PURE projection (#4762): a due until_merged release reads
			// as until_merged_satisfied and is never committed here.
			hold, err := s.projectRunDispatchHold(ctx, r)
			if err != nil {
				failHold(watchUnavailable{Source: watchSourceDispatchHold, Reason: watchReasonReadFailed, RunID: r.ID.String()})
			}
			// The viewer's projection (E116.46 / #6198): an inherited hold
			// whose held ancestor this caller could not GET directly
			// (runRowVisible) renders redacted as {held, inherited}. It is
			// never nil for a held run, so the stranded classifier below
			// still sees the run as held.
			projected := hold.forViewer(c.runRowVisible, c.lineageAdmits)
			// An unknown until_merged target keeps the hold (fails toward
			// held), so the stranded lists stay evaluable: addUnavailable,
			// not failHold. Derived from the PROJECTED hold, so a hidden
			// ancestor's unknown target names nothing.
			if u := watchUntilMergedUnavailable(r.ID, projected); u != nil {
				c.addUnavailable(*u)
			}
			ls.hold = projected
			clear, err := c.latestHoldClear(r)
			if err != nil {
				failHold(watchUnavailable{Source: watchSourceDispatchHold, Reason: watchReasonReadFailed, RunID: r.ID.String()})
			}
			ls.holdClear = clear
		}
		states = append(states, ls)
	}

	// (7a) Merge queue views (before the concurrency read, which needs the
	// live entries' pass stages).
	queue := c.readMergeQueue()

	// (4) ONE concurrency read over every live run's stages and every live
	// queue entry's pass stage.
	var stageIDs []uuid.UUID
	for _, ls := range states {
		for _, st := range ls.stages {
			if st != nil {
				stageIDs = append(stageIDs, st.ID)
			}
		}
	}
	for _, q := range queue {
		for _, p := range q.pass {
			if p.stage != nil {
				stageIDs = append(stageIDs, p.stage.ID)
			}
		}
	}
	var statuses map[uuid.UUID]concurrency.Status
	var slotErr error
	switch {
	case s.cfg.Concurrency == nil:
		slotErr = errWatchSourceUnconfigured
	case len(stageIDs) == 0:
		statuses = map[uuid.UUID]concurrency.Status{}
	default:
		statuses, slotErr = s.cfg.Concurrency.StatusForStages(ctx, stageIDs)
		if slotErr != nil {
			s.cfg.Logger.Warn("watch status: concurrency read failed", "repo", repo, "error", slotErr.Error())
		}
	}
	if slotErr != nil {
		u := watchUnavailableFor(watchSourceConcurrency, slotErr)
		c.addUnavailable(u)
		strandedFailed = append(strandedFailed, u)
	}

	// Runs, stages and redacted concurrency blocks.
	var blocks []watchConcurrencyBlock
	for _, ls := range states {
		wr := watchRun{
			RunID: ls.run.ID, WorkflowID: ls.run.WorkflowID, State: string(ls.run.State),
			RunnerKind: string(ls.run.RunnerKind), AutoDispatch: ls.run.AutoDispatch,
			CreatedAt: ls.run.CreatedAt, UpdatedAt: ls.run.UpdatedAt, DispatchHold: ls.hold,
		}
		if ls.stagesOK {
			out := make([]watchStage, 0, len(ls.stages))
			for _, st := range ls.stages {
				if st == nil {
					continue
				}
				ws := watchStage{ID: st.ID, Type: string(st.Type), State: string(st.State), Sequence: st.Sequence, UpdatedAt: st.UpdatedAt}
				if slotErr == nil {
					if status, ok := statuses[st.ID]; ok {
						ws.Concurrency = watchRedactConcurrency(toStageConcurrency(status), c.local)
						if c.seat {
							watchWithholdHostGroupCounts(ws.Concurrency)
						}
						blocks = append(blocks, watchConcurrencyBlock{RunID: ls.run.ID, StageID: st.ID, Block: ws.Concurrency})
					}
				}
				out = append(out, ws)
			}
			wr.Stages = &out
		}
		resp.Runs = append(resp.Runs, wr)
	}
	if slotErr == nil && !stagesFailed {
		groups := watchConcurrencyGroups(blocks, c.local)
		resp.ConcurrencyGroups = &groups
	}

	// (5) Heartbeats: the caller's own listing for host_dispatchers.
	if c.loader == nil {
		u := watchUnavailableFor(watchSourceHostDispatcherHeartbeats, errWatchSourceUnconfigured)
		c.addUnavailable(u)
		strandedFailed = append(strandedFailed, u)
	} else if recs, err := c.loader(caller); err != nil {
		u := watchUnavailableFor(watchSourceHostDispatcherHeartbeats, err)
		c.addUnavailable(u)
		strandedFailed = append(strandedFailed, u)
	} else {
		hd := watchHostDispatchers(caller, recs, c.local, c.now)
		resp.HostDispatchers = &hd
	}
	if c.seat {
		resp.HostDispatchers = nil
		c.addUnavailable(watchWithheld(watchSourceHostDispatchers, watchWithheldHostDispatchersDetail))
		c.addUnavailable(watchWithheld(watchSourceAwaitingHostCounts, watchWithheldAwaitingDetail))
		c.addUnavailable(watchWithheld(watchSourceConcurrencyHostGroups, watchWithheldConcurrencyDetail))
	}

	// (7b) Merge queue overlay.
	resp.MergeQueue = c.overlayMergeQueue(queue, statuses, slotErr)

	// (8) Pending scope amendments on the visible live runs.
	resp.PendingAmendments = c.pendingAmendments(live)

	// (8b) Cross-campaign overlap over the visible live runs. It is fed
	// resp.RunsTruncated: the local `truncated` was reassigned by
	// listCampaigns (C1).
	resp.CrossCampaignOverlap = c.watchClearanceStatusOverlap(live, resp.RunsTruncated, camps)

	// (9) Stranded and dispatcher-blocked stages.
	cands := make([]watchStrandedCandidate, 0, len(states))
	for _, ls := range states {
		if !ls.stagesOK {
			continue
		}
		cand := watchStrandedCandidate{Run: ls.run, Stages: ls.stages, Hold: ls.hold,
			LatestHoldClear: ls.holdClear, Now: c.now, Bound: watchStatusStrandedAfter}
		if active := watchActiveStage(ls.stages); active != nil && slotErr == nil {
			if st, ok := statuses[active.ID]; ok {
				cand.Slot = &st
			}
		}
		if c.loader != nil {
			recs, err := c.loader(ls.run.AccountID)
			if err != nil {
				u := watchUnavailableFor(watchSourceHostDispatcherHeartbeats, err)
				c.addUnavailable(u)
				strandedFailed = append(strandedFailed, u)
			}
			cand.Records = watchRecordsForAccount(ls.run.AccountID, recs)
		}
		cands = append(cands, cand)
	}
	resp.watchStrandedSection, _ = watchStrandedStages(cands, strandedFailed)

	resp.Unavailable = append(c.unavail, watchNotImplementedSources()...)
	containWatchStatus(resp)
	return resp, nil
}

// watchRecordsForAccount keeps the heartbeats in acct's partition (its own
// and untenanted rows; untenanted rows only for an untenanted run), the
// store's List contract re-applied, so another account's paused or capped
// dispatcher never blocks or excludes this run's stage.
func watchRecordsForAccount(acct string, recs []dispatcherheartbeat.Record) []dispatcherheartbeat.Record {
	out := make([]dispatcherheartbeat.Record, 0, len(recs))
	for _, rec := range recs {
		if watchRowVisible(acct, rec.AccountID) {
			out = append(out, rec)
		}
	}
	return out
}

// listLiveRuns lists the repository's pending and running runs, filtered
// through accountVisible, oldest first.
func (c *watchComposer) listLiveRuns() ([]*run.Run, bool, error) {
	var out []*run.Run
	truncated := false
	for _, state := range []run.State{run.StatePending, run.StateRunning} {
		rows, err := c.s.cfg.RunRepo.ListRuns(c.ctx, run.ListRunsFilter{
			Repo: c.repo, AccountID: c.caller, State: string(state), Limit: watchStatusRunLimit})
		if err != nil {
			return nil, false, err
		}
		if len(rows) >= watchStatusRunLimit {
			truncated = true
		}
		for _, r := range rows {
			c.runs[r.ID] = r
			if r.Repo == c.repo && c.accountVisible(r.AccountID) {
				out = append(out, r)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, truncated, nil
}

// listCampaigns lists the repository's running and paused campaigns whose
// owning account (GetCampaignAccountID) is visible (accountVisible). A lookup error fails
// closed: the campaign is dropped and campaign_account is named unavailable.
func (c *watchComposer) listCampaigns() ([]*campaign.Campaign, bool, error) {
	var out []*campaign.Campaign
	truncated := false
	for _, state := range []campaign.State{campaign.StateRunning, campaign.StatePaused} {
		rows, err := c.s.cfg.CampaignRepo.ListCampaigns(c.ctx, campaign.ListCampaignsFilter{
			Repo: c.repo, State: string(state), AccountID: c.caller, Limit: watchStatusCampaignLimit})
		if err != nil {
			return nil, false, err
		}
		if len(rows) >= watchStatusCampaignLimit {
			truncated = true
		}
		for _, cp := range rows {
			if cp.Repo != c.repo {
				continue
			}
			acct, err := c.s.cfg.CampaignRepo.GetCampaignAccountID(c.ctx, cp.ID)
			if err != nil {
				c.addUnavailable(watchUnavailable{Source: watchSourceCampaignAccount, Reason: watchReasonReadFailed,
					Detail: "a campaign's owning account could not be read; it is omitted"})
				continue
			}
			if c.accountVisible(acct) {
				out = append(out, cp)
			}
		}
	}
	return out, truncated, nil
}

// watchCampaignItems is the ONLY item read of the watch status. It is a
// plain list: never the campaign status read's reconcile-on-read.
func (s *Server) watchCampaignItems(ctx context.Context, c *campaign.Campaign) ([]*campaign.Item, error) {
	return s.cfg.CampaignRepo.ListCampaignItemsForCampaign(ctx, c.ID)
}

// composeCampaign builds one campaign's section.
func (c *watchComposer) composeCampaign(cp *campaign.Campaign) watchCampaign {
	out := watchCampaign{Campaign: toCampaignResponse(cp)}
	// operator_agent is caller-written delegation JSON stored verbatim; its
	// string members are unbounded and raw JSON cannot be enveloped, so the
	// watch read omits it (the campaign status read still returns it).
	out.Campaign.OperatorAgent = nil
	items, err := c.s.watchCampaignItems(c.ctx, cp)
	if err != nil {
		c.addUnavailable(watchUnavailable{Source: watchSourceCampaignItems, Reason: watchReasonReadFailed, CampaignID: cp.ID.String()})
	} else {
		out.Items, out.PendingAmendments = c.composeItems(cp, items)
		roll := toCampaignRollupPayload(campaign.NextEligible(items))
		out.Rollup = &roll
	}
	hold, err := c.s.cfg.CampaignRepo.GetDispatchHold(c.ctx, cp.ID)
	switch {
	case err != nil:
		c.addUnavailable(watchUnavailable{Source: watchSourceDispatchHold, Reason: watchReasonReadFailed, CampaignID: cp.ID.String()})
	case hold != nil:
		ref := ""
		for _, it := range items {
			if it.ID == hold.HotfixItemID {
				ref = it.IssueRef
			}
		}
		out.DispatchHold = toDispatchHoldPayload(hold, ref)
	}
	return out
}

// composeItems builds the items, each with its awaiting block and plan_gate
// for a VISIBLE linked run (runRowVisible: account and, in another
// repository, repository visibility), and the campaign's pending amendments.
// A linked run that is foreign, in a repository the caller cannot see, or
// unreadable is dropped: the item keeps its row but loses run_id, awaiting,
// plan_gate and pause_reason's run/stage ids.
func (c *watchComposer) composeItems(cp *campaign.Campaign, items []*campaign.Item) (*[]watchCampaignItem, *campaignPendingAmendmentsPayload) {
	visibleRun := make(map[uuid.UUID]*run.Run, len(items))
	// K1: the amendment walk is seeded from COPIES whose foreign linked run
	// is cleared, so a foreign run's amendments are never enumerated.
	seeds := make([]*campaign.Item, 0, len(items))
	for _, it := range items {
		cp2 := *it
		if it.RunID != nil {
			if r, err := c.getRun(*it.RunID); err == nil && c.runRowVisible(r) {
				visibleRun[*it.RunID] = r
			} else {
				cp2.RunID = nil
			}
		}
		seeds = append(seeds, &cp2)
	}
	pending := c.campaignPendingAmendments(cp, seeds)

	out := make([]watchCampaignItem, 0, len(items))
	for i, it := range items {
		wi := watchCampaignItem{campaignItemResponse: toCampaignItemResponse(it)}
		wi.PauseReason = c.visiblePauseReason(it.PauseReason, seeds[i].RunID != nil)
		r := (*run.Run)(nil)
		if it.RunID != nil {
			r = visibleRun[*it.RunID]
		}
		if r == nil {
			wi.RunID = nil
			out = append(out, wi)
			continue
		}
		// The no-write variant: its dispatch hold is the pure projection,
		// rendered through runRowVisible (E116.46 / #6198).
		wi.Awaiting = c.s.campaignItemAwaitingProjected(c.ctx, cp, it, true, pending, c.loader, c.runRowVisible)
		if c.seat {
			watchWithholdAwaitingHostCounts(wi.Awaiting)
		}
		if wi.Awaiting == nil && it.State == campaign.ItemStateRunning && !r.State.IsTerminal() {
			c.addUnavailable(watchUnavailable{Source: watchSourceCampaignItemAwaiting, Reason: watchReasonNotDerived,
				CampaignID: cp.ID.String(), ItemID: it.ID.String()})
		}
		if !it.State.IsTerminal() {
			wi.PlanGate = c.itemPlanGate(r)
		}
		out = append(out, wi)
	}
	return &out, pending
}

// visiblePauseReason copies pr, dropping its run and stage ids when the
// item's linked run was dropped or the run it names is not visible (K3).
func (c *watchComposer) visiblePauseReason(pr *campaign.PauseReason, linkedVisible bool) *campaign.PauseReason {
	if pr == nil {
		return nil
	}
	out := *pr
	keep := linkedVisible && pr.RunID != nil
	if keep {
		ok, err := c.runVisible(*pr.RunID)
		keep = err == nil && ok
	}
	if !keep {
		out.RunID, out.StageID = nil, nil
	}
	return &out
}

// itemPlanGate derives plan_gate from the linked run's own stages and its
// effective dispatch hold.
func (c *watchComposer) itemPlanGate(r *run.Run) *watchPlanGate {
	stages, err := c.listStages(r.ID)
	if err != nil {
		c.addUnavailable(watchUnavailable{Source: watchSourceRunStages, Reason: watchReasonReadFailed, RunID: r.ID.String()})
		return nil
	}
	var hold *runDispatchHoldPayload
	var holdErr error
	if c.s.cfg.AuditRepo == nil {
		holdErr = errWatchSourceUnconfigured
	} else {
		// The PURE projection (#4762): the watch status writes nothing.
		hold, holdErr = c.s.projectRunDispatchHold(c.ctx, r)
		// until_merged unavailable entries come from the VIEWER's projection
		// (E116.46 / #6198), so a hidden ancestor's unknown target names
		// nothing.
		if u := watchUntilMergedUnavailable(r.ID, hold.forViewer(c.runRowVisible, c.lineageAdmits)); u != nil {
			c.addUnavailable(*u)
		}
	}
	// The presence decision keeps the UNREDACTED hold: a hidden ancestor's
	// hold still suppresses plan_gate, which renders no hold field.
	gate, u := watchItemPlanGate(r.ID, stages, hold, holdErr)
	if u != nil {
		c.addUnavailable(*u)
	}
	return gate
}

// campaignPendingAmendments runs the campaign-wide enumeration over seeds
// (foreign linked runs already cleared) and keeps an amendment only when its
// own run, its item_run_id and every run on its lineage up to the item run
// are visible (K1). A failed read names scope_amendments unavailable.
func (c *watchComposer) campaignPendingAmendments(cp *campaign.Campaign, seeds []*campaign.Item) *campaignPendingAmendmentsPayload {
	if c.s.cfg.ScopeAmendmentRepo == nil {
		c.addUnavailable(watchUnavailableFor(watchSourceScopeAmendments, errWatchSourceUnconfigured))
		return nil
	}
	// The watch read's ONE lineage viewer (D108 F6): the top-level
	// pending_amendments and every campaign's share one lookup budget.
	payload, err := c.s.campaignPendingAmendmentsWith(c.ctx, c.lineageViewer(), seeds)
	if err != nil {
		c.addUnavailable(watchUnavailable{Source: watchSourceScopeAmendments, Reason: watchReasonReadFailed, CampaignID: cp.ID.String()})
		return nil
	}
	kept := make([]campaignPendingAmendmentPayload, 0, len(payload.Items))
	for _, e := range payload.Items {
		ok, err := c.amendmentLineageVisible(e)
		if err != nil {
			c.addUnavailable(watchUnavailable{Source: watchSourceScopeAmendments, Reason: watchReasonReadFailed, CampaignID: cp.ID.String(),
				Detail: "an amendment's run lineage could not be read; it is omitted"})
			continue
		}
		if ok {
			kept = append(kept, e)
		}
	}
	payload.Items = kept
	return &payload
}

// amendmentLineageVisible walks from the amendment's run up its lineage to
// the item run (at most maxCampaignAncestorDepth hops), requiring every run on
// the way, and the item run, to be visible.
func (c *watchComposer) amendmentLineageVisible(e campaignPendingAmendmentPayload) (bool, error) {
	itemRun, err := uuid.Parse(e.ItemRunID)
	if err != nil {
		return false, nil
	}
	if ok, err := c.runVisible(itemRun); err != nil || !ok {
		return false, err
	}
	cur := e.Amendment.RunID
	for hops := 0; hops <= maxCampaignAncestorDepth; hops++ {
		r, err := c.getRun(cur)
		if err != nil {
			return false, err
		}
		if !c.runRowVisible(r) {
			return false, nil
		}
		if cur == itemRun {
			return true, nil
		}
		for _, link := range []*uuid.UUID{r.DecomposedFrom, r.ParentRunID} {
			if link == nil {
				continue
			}
			if ok, err := c.runVisible(*link); err != nil || !ok {
				return false, err
			}
		}
		next := runParentID(r)
		if next == nil {
			return true, nil
		}
		cur = *next
	}
	return true, nil
}

// latestHoldClear is the newest run_dispatch_hold_cleared on r and its
// ancestors (runParentID, at most maxCampaignAncestorDepth hops, stopping at
// a missing parent or a cycle like resolveRunDispatchHold).
//
// An ancestor's clears are folded only when the caller could GET that
// ancestor directly (runRowVisible, #6201): the stranded since is rendered,
// so a hidden ancestor's clear time would otherwise disclose activity on a
// run outside the caller's visibility (and pull since forward on its
// account). The run itself is always folded (the handler already admitted
// it). The walk does not stop at a hidden ancestor: a VISIBLE
// grand-ancestor's clear still counts, and the hop limit, cycle and
// not-found handling are unchanged.
func (c *watchComposer) latestHoldClear(r *run.Run) (time.Time, error) {
	var latest time.Time
	cur := r
	seen := map[uuid.UUID]bool{cur.ID: true}
	for hops := 0; ; hops++ {
		if hops == 0 || c.runRowVisible(cur) {
			rows, err := c.s.cfg.AuditRepo.ListForRunByCategory(c.ctx, cur.ID, CategoryRunDispatchHoldCleared)
			if err != nil {
				return time.Time{}, err
			}
			for _, e := range rows {
				if e != nil && e.Timestamp.After(latest) {
					latest = e.Timestamp
				}
			}
		}
		parent := runParentID(cur)
		if parent == nil || seen[*parent] || hops >= maxCampaignAncestorDepth {
			return latest, nil
		}
		next, err := c.getRun(*parent)
		if errors.Is(err, run.ErrNotFound) {
			return latest, nil
		}
		if err != nil {
			return time.Time{}, err
		}
		seen[next.ID] = true
		cur = next
	}
}

// watchQueuePass is one live entry's pass stage (the run's newest implement
// stage) or the error that kept it unknown.
type watchQueuePass struct {
	stage *run.Stage
	err   error
}

// watchQueueRead is one base's view, already filtered to visible runs, and
// its live entries' pass stages keyed by entry id.
type watchQueueRead struct {
	view mergeQueueBaseView
	pass map[string]watchQueuePass
}

// readMergeQueue reads every active base of the caller's account on this
// repository and applies ONE visibility decision per run to entries[],
// head_of_line and ejections[] (K4). A run read error names merge_queue
// unavailable and drops the entry, never silently. nil (the section omitted,
// named unavailable) with the queue unwired, its base listing failed, or any
// one base's view read failed: a partial list would read as the whole queue.
func (c *watchComposer) readMergeQueue() []watchQueueRead {
	if c.s.cfg.MergeQueue == nil {
		c.addUnavailable(watchUnavailableFor(watchSourceMergeQueue, errWatchSourceUnconfigured))
		return nil
	}
	all, err := c.s.cfg.MergeQueue.ActiveBases(c.ctx)
	if err != nil {
		c.addUnavailable(watchUnavailable{Source: watchSourceMergeQueue, Reason: watchReasonReadFailed})
		return nil
	}
	out := []watchQueueRead{}
	baseFailed := false
	for _, b := range all {
		if b.AccountID != c.caller || b.Repo != c.repo {
			continue
		}
		view, err := c.s.mergeQueueBaseViewFor(c.ctx, b)
		if err != nil {
			c.addUnavailable(watchUnavailable{Source: watchSourceMergeQueue, Reason: watchReasonReadFailed,
				Detail: "a base could not be read; merge_queue is omitted"})
			baseFailed = true
			continue
		}
		visible := func(raw string) bool {
			id, err := uuid.Parse(raw)
			if err != nil {
				return false
			}
			ok, err := c.runVisible(id)
			if err != nil {
				c.addUnavailable(watchUnavailable{Source: watchSourceMergeQueue, Reason: watchReasonReadFailed,
					Detail: "a queue entry's run could not be read; it is omitted"})
				return false
			}
			return ok
		}
		q := watchQueueRead{pass: map[string]watchQueuePass{}}
		q.view = view
		q.view.Entries = make([]mergeQueueEntryView, 0, len(view.Entries))
		for _, e := range view.Entries {
			if !visible(e.RunID) {
				continue
			}
			q.view.Entries = append(q.view.Entries, e)
			if e.State == string(mergequeue.StateLive) {
				q.pass[e.EntryID] = c.passStage(e.RunID)
			}
		}
		if view.HeadOfLine != nil && !visible(view.HeadOfLine.RunID) {
			q.view.HeadOfLine = nil
		}
		q.view.Ejections = make([]mergeQueueEjectionView, 0, len(view.Ejections))
		for _, ej := range view.Ejections {
			if visible(ej.RunID) {
				q.view.Ejections = append(q.view.Ejections, ej)
			}
		}
		out = append(out, q)
	}
	if baseFailed {
		// A partial list would read as the whole queue (and one failed base
		// alone as an empty one), so the section is omitted.
		return nil
	}
	return out
}

// passStage is the entry run's newest implement stage, the stage a verify
// pass runs as; none when that stage runs a train candidate pass
// (stageRunsTrainPass, #5648).
func (c *watchComposer) passStage(rawRunID string) watchQueuePass {
	id, err := uuid.Parse(rawRunID)
	if err != nil {
		return watchQueuePass{err: err}
	}
	stages, err := c.listStages(id)
	if err != nil {
		return watchQueuePass{err: err}
	}
	var pass *run.Stage
	for _, st := range stages {
		if st != nil && st.Type == run.StageTypeImplement && (pass == nil || st.Sequence > pass.Sequence) {
			pass = st
		}
	}
	train, err := c.s.stageRunsTrainPass(c.ctx, id, pass)
	if err != nil {
		return watchQueuePass{err: err}
	}
	if train {
		// A train candidate pass (ADR-150 D3) is not the entry's depth-1
		// pass: no pass stage, so the phase is omitted (#5648).
		return watchQueuePass{}
	}
	return watchQueuePass{stage: pass}
}

// overlayMergeQueue applies the queue-phase overlay to every base; nil when
// the queue read is unavailable.
func (c *watchComposer) overlayMergeQueue(queue []watchQueueRead, statuses map[uuid.UUID]concurrency.Status, slotErr error) *[]watchQueueBase {
	if queue == nil {
		return nil
	}
	out := make([]watchQueueBase, 0, len(queue))
	for _, q := range queue {
		overlays := map[string]watchQueueOverlay{}
		for _, e := range q.view.Entries {
			p, ok := q.pass[e.EntryID]
			var slot *concurrency.Status
			if ok && p.stage != nil && slotErr == nil {
				if st, found := statuses[p.stage.ID]; found {
					slot = &st
				}
			}
			ov := watchQueuePhase(e.RunID, e.Phase, e.State == string(mergequeue.StateLive), p.stage, p.err, slot, slotErr)
			if c.seat && ov.Fields.VerifySlot != nil && watchHostScopedGroup(ov.Fields.VerifySlot.Group, "") {
				vs := *ov.Fields.VerifySlot
				vs.Position = 0
				ov.Fields.VerifySlot = &vs
			}
			if ov.Unavailable != nil {
				c.addUnavailable(*ov.Unavailable)
			}
			overlays[e.EntryID] = ov
		}
		out = append(out, watchOverlayQueueBase(q.view, overlays))
	}
	return &out
}

// pendingAmendments lists the pending scope amendments of every visible live
// run, oldest first; nil when the store is unwired or a read failed.
func (c *watchComposer) pendingAmendments(live []*run.Run) *[]watchPendingAmendmentView {
	if c.s.cfg.ScopeAmendmentRepo == nil {
		c.addUnavailable(watchUnavailableFor(watchSourceScopeAmendments, errWatchSourceUnconfigured))
		return nil
	}
	out := []watchPendingAmendmentView{}
	failed := false
	for _, r := range live {
		rows, _, err := c.s.buildScopeAmendmentItems(c.ctx, r.ID)
		if err != nil {
			c.addUnavailable(watchUnavailable{Source: watchSourceScopeAmendments, Reason: watchReasonReadFailed, RunID: r.ID.String()})
			failed = true
			continue
		}
		for _, a := range rows {
			if a.Status == string(scopeamendment.StatusPending) {
				// D108 R3 (#6201): the reason is projected through the
				// request's lineage viewer (bounded lookups, own id kept).
				a.Reason = c.lineageViewer().projectText(a.Reason, r.ID)
				out = append(out, watchPendingAmendment(a, c.now))
			}
		}
	}
	if failed {
		return nil
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].RequestedAt.Before(out[j].RequestedAt) })
	return &out
}
