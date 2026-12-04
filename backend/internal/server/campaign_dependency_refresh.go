package server

// campaign_dependency_refresh.go is the MONOTONE campaign dependency refresh
// (E86.47 / #4358): a campaign's DAG is no longer frozen at assembly. Native
// blocked-by links and `Depends-on:` lines are re-read for members that have
// not started, and any edge the tracker now reports that the persisted
// depends_on lacks is ADDED — never removed — through the same repository
// transaction the append verb uses (campaign.AppendCampaignItems), recorded
// before commit as campaign_dependencies_refreshed.
//
// Two triggers. GET /status runs it for every unstarted member, single-flight
// per campaign with a 30 s minimum interval, and never fails the read. The
// start verb runs it for the TARGET item only and fails CLOSED: starting after
// an unobserved or unrecorded dependency change is the hazard. Both run only
// for a caller whose account owns the campaign (or the campaign is untenanted)
// and who can see the repo, so a read can never let a foreign caller drive a
// forge read or a write.
//
// The status trigger additionally requires write:campaigns
// (campaignStatusRefreshScopeHeld): a read-scoped poll, a run-bound token and
// an anonymous caller still get the 200 and the persisted DAG, but drive no
// tracker read and no write. The start route already requires write:campaigns
// (requireWriteScope), so it needs no second check.
//
// Monotone means a tracker edit can only HOLD an item, never release one:
// removing a native link or a Depends-on line changes nothing persisted. The
// one exception is an operator's RECORDED drop (E86.95 / #4512,
// campaign_drop_dependencies.go): an edge the operator released is never
// re-added while the tracker still reports it. It is skipped at three points:
// the pre-write filter here, the under-lock filter in AppendCampaignItems, and
// the replay of the status gate's cached hold (excludeDroppedFromHold). An
// edge onto a non-member is held and marked external; an unparsable target is
// reported and never written; a running item is skipped and reported, never
// interrupted; a cycle closed by tracker edges among members is held (both
// items stay blocked) and named, never released.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
)

// categoryCampaignDependenciesRefreshed is the audit category written, before
// commit, by every refresh that adds an edge. Registered in
// audit/categories.go.
const categoryCampaignDependenciesRefreshed = "campaign_dependencies_refreshed"

// campaignDependencyRefreshMinInterval is the status trigger's minimum spacing
// per campaign: a refresh that finished (successfully OR on a forge error)
// less than this long ago is not re-run by a status poll. The start trigger is
// not gated.
const campaignDependencyRefreshMinInterval = 30 * time.Second

// Refresh triggers, carried on the audit row.
const (
	refreshTriggerStatus = "status"
	refreshTriggerStart  = "start"
)

// Skip reasons reported on the status response's dependency_refresh block.
const (
	refreshSkippedInFlight      = "in_flight"
	refreshSkippedMinInterval   = "min_interval"
	refreshSkippedForeign       = "foreign_account"
	refreshSkippedRepoInvisible = "repo_not_visible"
	refreshSkippedNoCandidates  = "no_candidates"
	// refreshSkippedInsufficientScope: the status caller does not hold
	// write:campaigns, or is a run-bound token or anonymous.
	refreshSkippedInsufficientScope = "insufficient_scope"
)

// errDependencyRefreshForge: the tracker read failed, so nothing was observed.
// errDependencyRefreshUnrecorded: an observed change could not be recorded on
// the audit chain, so the transaction rolled back and nothing was written.
// errDependencyRefreshPersist: any other repository failure, nothing written.
var (
	errDependencyRefreshForge      = errors.New("campaign dependency refresh: tracker read failed")
	errDependencyRefreshUnrecorded = errors.New("campaign dependency refresh: change could not be recorded")
	errDependencyRefreshPersist    = errors.New("campaign dependency refresh: change could not be written")
)

// dependencyRefreshOpts selects the trigger. target narrows the candidates to
// one item (the start trigger). strictRecord makes an unrecordable change an
// error the caller must fail closed on; without it the caller still gets the
// observed additions so it can HOLD them in its response.
type dependencyRefreshOpts struct {
	trigger      string
	target       *uuid.UUID
	strictRecord bool
}

// dependencyRefreshAddition is one item's newly observed edges. External are
// the subset onto non-members (held, marked external).
type dependencyRefreshAddition struct {
	IssueRef string   `json:"issue_ref"`
	Refs     []string `json:"refs"`
	External []string `json:"external,omitempty"`
}

// dependencyRefreshResult is what one refresh observed and did.
type dependencyRefreshResult struct {
	Performed     bool
	SkippedReason string
	// Added are the observed additions. When Committed is false they were NOT
	// persisted (the caller holds them in its response only).
	Added          []dependencyRefreshAddition
	Committed      bool
	SkippedStarted []string
	Unparsable     []string
	CycleMembers   []string
	Warnings       []string
	// observed is Added keyed by item id, for the caller's hold overlay.
	observed map[uuid.UUID][]string
}

// dependencyRefreshPayload is the status response's dependency_refresh block.
type dependencyRefreshPayload struct {
	Performed      bool                        `json:"performed"`
	SkippedReason  string                      `json:"skipped_reason,omitempty"`
	Added          []dependencyRefreshAddition `json:"added,omitempty"`
	Committed      bool                        `json:"committed"`
	SkippedStarted []string                    `json:"skipped_started,omitempty"`
	Unparsable     []string                    `json:"unparsable,omitempty"`
	CycleMembers   []string                    `json:"cycle_members,omitempty"`
	Warnings       []string                    `json:"warnings,omitempty"`
}

func (r *dependencyRefreshResult) payload() dependencyRefreshPayload {
	return dependencyRefreshPayload{
		Performed:      r.Performed,
		SkippedReason:  r.SkippedReason,
		Added:          r.Added,
		Committed:      r.Committed,
		SkippedStarted: r.SkippedStarted,
		Unparsable:     r.Unparsable,
		CycleMembers:   r.CycleMembers,
		Warnings:       r.Warnings,
	}
}

// campaignDependencyRefreshGate is the status trigger's per-campaign
// single-flight + minimum-interval gate. Process-local by design.
type campaignDependencyRefreshGate struct {
	mu    sync.Mutex
	slots map[uuid.UUID]*campaignDependencyRefreshSlot
}

type campaignDependencyRefreshSlot struct {
	inFlight     bool
	lastFinished time.Time
	// held is the last UNRECORDED observation (audit or write failure). Every
	// status read until a later refresh records it still holds it, so a poll
	// inside the interval never reports a newly blocked item eligible.
	// Process-local, like the gate: a restart drops it and the next refresh
	// re-observes.
	held *heldDependencyEdges
}

// heldDependencyEdges is an observation a refresh could not record.
type heldDependencyEdges struct {
	observed map[uuid.UUID][]string
	added    []dependencyRefreshAddition
	warnings []string
}

// carryInto folds the hold into a result that observed nothing of its own (a
// skipped poll, or a tracker read failure), so holdObservedEdges still holds
// the blocked items and the warning still names the missing record.
func (h *heldDependencyEdges) carryInto(res *dependencyRefreshResult) {
	if h == nil || res == nil || len(res.observed) > 0 {
		return
	}
	res.observed = h.observed
	res.Added = h.added
	res.Warnings = append(res.Warnings, h.warnings...)
}

// tryAcquire claims the campaign's slot without blocking. It refuses with
// in_flight while another refresh runs, and with min_interval when the last
// one finished less than campaignDependencyRefreshMinInterval before now; a
// refusal returns the slot's unrecorded hold, if any.
func (g *campaignDependencyRefreshGate) tryAcquire(id uuid.UUID, now time.Time) (bool, string, *heldDependencyEdges) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.slots == nil {
		g.slots = map[uuid.UUID]*campaignDependencyRefreshSlot{}
	}
	sl := g.slots[id]
	if sl == nil {
		sl = &campaignDependencyRefreshSlot{}
		g.slots[id] = sl
	}
	if sl.inFlight {
		return false, refreshSkippedInFlight, sl.held
	}
	if !sl.lastFinished.IsZero() && now.Sub(sl.lastFinished) < campaignDependencyRefreshMinInterval {
		return false, refreshSkippedMinInterval, sl.held
	}
	sl.inFlight = true
	return true, "", nil
}

// release stamps lastFinished on EVERY completion — success, no-op, forge
// error or audit failure alike — so a failing tracker is retried at most once
// per interval rather than on every poll. It also updates the hold: an
// unrecorded observation replaces it; a refresh that read the tracker and
// recorded everything it observed (or observed nothing new) clears it; a
// tracker read failure, or no result at all, observed nothing and keeps it.
// It returns the hold the slot carries afterwards.
func (g *campaignDependencyRefreshGate) release(id uuid.UUID, now time.Time, res *dependencyRefreshResult, err error) *heldDependencyEdges {
	g.mu.Lock()
	defer g.mu.Unlock()
	sl := g.slots[id]
	if sl == nil {
		return nil
	}
	sl.inFlight = false
	sl.lastFinished = now
	switch {
	case res != nil && !res.Committed && len(res.observed) > 0:
		sl.held = &heldDependencyEdges{observed: res.observed, added: res.Added, warnings: res.Warnings}
	case res != nil && err == nil:
		sl.held = nil
	}
	return sl.held
}

// campaignRefreshAccess reports whether the caller may drive a refresh of c:
// its account owns c (or c is untenanted — the GetCampaignAccountID predicate
// enforceCampaignAccount applies) AND the repo-visibility filter admits c.Repo.
// Any lookup error denies. It writes nothing: the refresh is skipped, the
// caller's own request proceeds unchanged.
func (s *Server) campaignRefreshAccess(ctx context.Context, c *campaign.Campaign) (bool, string) {
	acct, err := s.cfg.CampaignRepo.GetCampaignAccountID(ctx, c.ID)
	if err != nil || (acct != "" && IdentityFrom(ctx).AccountID != acct) {
		return false, refreshSkippedForeign
	}
	f, err := s.repoFilterFor(ctx)
	if err != nil {
		return false, refreshSkippedRepoInvisible
	}
	if ok, err := f.allows(ctx, c.Repo); err != nil || !ok {
		return false, refreshSkippedRepoInvisible
	}
	return true, ""
}

// campaignStatusRefreshScopeHeld reports whether the caller may drive the
// GET /status dependency refresh. A run-bound token never does, even if it
// holds write:campaigns; an anonymous caller is denied; a cookie session
// passes because it carries no scope list (the same outcome requireWriteScope
// gives the write routes); a token must hold write:campaigns. It is separate
// from campaignRefreshAccess, which the start trigger and the dispatch-hold
// release share and which asserts account + visibility only.
func campaignStatusRefreshScopeHeld(id Identity) bool {
	if isRunBoundSubject(id.Subject) {
		return false
	}
	return identityHasGateScope(id, "write:campaigns")
}

// refreshCampaignDependenciesForStatus is the GET /status trigger: scope gate,
// then access gate, then the single-flight + minimum-interval gate, then a
// lenient refresh. It never fails the read. The scope gate runs before the
// interval gate, so a skipped poll neither stamps the slot nor reads, carries
// or clears its unrecorded hold. A poll the interval gate skips, and one whose
// tracker read fails, still carries the last unrecorded hold. Returns nil when
// the deployment disables the refresh.
func (s *Server) refreshCampaignDependenciesForStatus(ctx context.Context, c *campaign.Campaign, items []*campaign.Item) (res *dependencyRefreshResult) {
	if !s.cfg.CampaignDependencyRefresh {
		return nil
	}
	if !campaignStatusRefreshScopeHeld(IdentityFrom(ctx)) {
		return &dependencyRefreshResult{SkippedReason: refreshSkippedInsufficientScope}
	}
	if ok, reason := s.campaignRefreshAccess(ctx, c); !ok {
		return &dependencyRefreshResult{SkippedReason: reason}
	}
	ok, reason, held := s.campaignRefreshGate.tryAcquire(c.ID, s.nowFunc())
	if !ok {
		res = &dependencyRefreshResult{SkippedReason: reason}
		held.carryInto(res)
		s.excludeDroppedFromHold(ctx, c, items, res)
		return res
	}
	var err error
	defer func() {
		s.campaignRefreshGate.release(c.ID, s.nowFunc(), res, err).carryInto(res)
		s.excludeDroppedFromHold(ctx, c, items, res)
	}()
	res, err = s.refreshCampaignDependencies(ctx, c, items, dependencyRefreshOpts{trigger: refreshTriggerStatus})
	if err != nil {
		s.cfg.Logger.WarnContext(ctx, "campaign dependency refresh failed on status read; serving the persisted DAG",
			"campaign_id", c.ID.String(), "error", err.Error())
	}
	return res
}

// excludeDroppedFromHold filters an UNCOMMITTED hold (the gate slot's cached
// observation, or this refresh's own unrecorded one) through the campaign's
// RECORDED dropped edges (#4512) before holdObservedEdges applies it, so an
// edge the operator dropped after the hold was cached never re-blocks its
// item. It consults the committed record on every replay rather than clearing
// the slot, so a refresh that read the dropped set before a drop committed and
// then re-cached the edge still cannot re-block it. It runs only when there is
// a hold, so a poll with nothing held makes no extra read. It builds NEW
// observed / Added values and never filters the slot's shared ones in place. A
// read error keeps the hold unfiltered and warns (failing toward blocked).
func (s *Server) excludeDroppedFromHold(ctx context.Context, c *campaign.Campaign, items []*campaign.Item, res *dependencyRefreshResult) {
	if res == nil || res.Committed || len(res.observed) == 0 {
		return
	}
	dropped, err := s.cfg.CampaignRepo.ListDroppedDependencies(ctx, c.ID)
	if err != nil {
		res.Warnings = append(append([]string(nil), res.Warnings...),
			"the recorded dependency drops could not be read, so every held blocker is served unfiltered")
		return
	}
	observed := make(map[uuid.UUID][]string, len(res.observed))
	for id, refs := range res.observed {
		stillHeld := campaign.FilterDroppedAdditions(refs, dropped[id])
		if len(stillHeld) > 0 {
			observed[id] = stillHeld
		}
	}
	idByRef := make(map[string]uuid.UUID, len(items))
	for _, it := range items {
		idByRef[it.IssueRef] = it.ID
	}
	var added []dependencyRefreshAddition
	for _, a := range res.Added {
		var skip []string
		if id, ok := idByRef[a.IssueRef]; ok {
			skip = dropped[id]
		}
		refs := campaign.FilterDroppedAdditions(a.Refs, skip)
		if len(refs) == 0 {
			continue
		}
		var ext []string
		if len(a.External) > 0 {
			ext = campaign.FilterDroppedAdditions(a.External, skip)
		}
		added = append(added, dependencyRefreshAddition{IssueRef: a.IssueRef, Refs: refs, External: ext})
	}
	res.observed = observed
	res.Added = added
}

// refreshStartTarget is the start trigger: a STRICT refresh of the one target
// item. It returns ok=false after writing the refusal (502 on a tracker read
// failure, 503 when the change could not be recorded or written — nothing was
// started and nothing written). On success it returns the re-listed items when
// an edge was added, else nil. A foreign or repo-invisible caller, a disabled
// deployment, or a started target skip it with zero forge reads and writes.
func (s *Server) refreshStartTarget(w http.ResponseWriter, r *http.Request, c *campaign.Campaign, item *campaign.Item, items []*campaign.Item) ([]*campaign.Item, bool) {
	if !s.cfg.CampaignDependencyRefresh || item.RunID != nil ||
		(item.State != campaign.ItemStatePending && item.State != campaign.ItemStateBlocked) {
		return nil, true
	}
	if ok, _ := s.campaignRefreshAccess(r.Context(), c); !ok {
		return nil, true
	}
	target := item.ID
	res, err := s.refreshCampaignDependencies(r.Context(), c, items, dependencyRefreshOpts{
		trigger: refreshTriggerStart, target: &target, strictRecord: true,
	})
	switch {
	case errors.Is(err, errDependencyRefreshForge):
		s.writeError(w, r, http.StatusBadGateway, "campaign_dependency_refresh_failed",
			"the item's dependencies could not be re-read from the tracker, so nothing was started; retry shortly",
			map[string]any{"campaign_id": c.ID.String(), "issue_ref": item.IssueRef, internalCauseKey: err.Error()})
		return nil, false
	case err != nil:
		s.writeError(w, r, http.StatusServiceUnavailable, "campaign_dependency_audit_failed",
			"a newly observed dependency could not be recorded, so nothing was written and nothing was started; retry shortly",
			map[string]any{"campaign_id": c.ID.String(), "issue_ref": item.IssueRef, internalCauseKey: err.Error()})
		return nil, false
	}
	if !res.Committed || len(res.Added) == 0 {
		return nil, true
	}
	relisted, lerr := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(r.Context(), c.ID)
	if lerr != nil {
		// The edge IS committed; without a fresh list the gate below would read
		// the pre-refresh DAG, so hold the observed edges on the stale slice.
		return holdObservedEdges(items, &dependencyRefreshResult{observed: res.observed}), true
	}
	return relisted, true
}

// refreshCampaignDependencies re-reads the tracker for the unstarted members
// (only opts.target on the start trigger) and adds every newly observed edge.
// It is a no-op unless Config.CampaignDependencyRefresh. When nothing is new
// it makes NO repository call and writes NO audit row; the recorded dropped
// edges (#4512) are read only once a candidate addition exists, and an
// addition that names only dropped edges is no addition.
//
// On error the result is still non-nil: a forge error observed nothing; an
// unrecordable or unwritable change carries the observed additions with
// Committed=false so a lenient caller can hold them in its response.
func (s *Server) refreshCampaignDependencies(ctx context.Context, c *campaign.Campaign, items []*campaign.Item, opts dependencyRefreshOpts) (*dependencyRefreshResult, error) {
	res := &dependencyRefreshResult{}
	if !s.cfg.CampaignDependencyRefresh {
		return res, nil
	}
	members := make(map[string]*campaign.Item, len(items))
	for _, it := range items {
		members[it.IssueRef] = it
	}
	var candidates []string
	for _, it := range items {
		if opts.target != nil && it.ID != *opts.target {
			continue
		}
		if (it.State == campaign.ItemStatePending || it.State == campaign.ItemStateBlocked) &&
			it.RunID == nil && campaign.ValidDependencyRef(it.IssueRef) {
			candidates = append(candidates, it.IssueRef)
		}
	}
	if len(candidates) == 0 {
		res.SkippedReason = refreshSkippedNoCandidates
		return res, nil
	}
	res.Performed = true

	src := createCampaignRequest{Repo: c.Repo, Items: candidates}
	epicRef, owner, name, refusal := validateCampaignSourceShape(src)
	if refusal == nil {
		var resolution *campaignSourceResolution
		resolution, refusal = s.resolveCampaignSource(ctx, time.Now(), src, epicRef, owner, name)
		if refusal == nil {
			return s.applyObservedDependencies(ctx, c, members, resolution, opts, res)
		}
	}
	res.Warnings = append(res.Warnings, "tracker read failed ("+refusal.Code+"); the persisted DAG is served unchanged")
	return res, fmt.Errorf("%w: %s: %s", errDependencyRefreshForge, refusal.Code, refusal.Message)
}

// applyObservedDependencies maps a resolution onto per-item additions and
// writes them through the append transaction.
func (s *Server) applyObservedDependencies(ctx context.Context, c *campaign.Campaign, members map[string]*campaign.Item, resolution *campaignSourceResolution, opts dependencyRefreshOpts, res *dependencyRefreshResult) (*dependencyRefreshResult, error) {
	observed := map[int][]string{}
	unparsable := map[string]bool{}
	note := func(from int, to string) {
		if !campaign.ValidDependencyRef(to) {
			unparsable[to] = true
			return
		}
		observed[from] = append(observed[from], to)
	}
	r := resolution.Result
	for _, e := range r.Edges {
		note(e.From, issueRefString(e.To))
	}
	for _, e := range r.DroppedEdges {
		note(e.From, e.TargetRef())
	}
	for _, e := range r.SatisfiedEdges {
		// A closed-as-completed MEMBER still gates by its member state; a
		// satisfied non-member holds nothing.
		if to := issueRefString(e.To); members[to] != nil {
			note(e.From, to)
		}
	}

	additions := map[uuid.UUID][]string{}
	external := map[string][]string{}
	for from, refs := range observed {
		it := members[issueRefString(from)]
		if it == nil {
			continue
		}
		var add []string
		for _, ref := range campaign.MergeDependsOn(nil, refs) {
			if containsRef(it.DependsOn, ref) || ref == it.IssueRef {
				continue
			}
			add = append(add, ref)
			if members[ref] == nil {
				external[it.IssueRef] = append(external[it.IssueRef], ref)
			}
		}
		if len(add) > 0 {
			additions[it.ID] = add
		}
	}
	for ref := range unparsable {
		res.Unparsable = append(res.Unparsable, ref)
	}
	sort.Strings(res.Unparsable)
	if len(additions) == 0 {
		// Nothing new: no repository call, no audit row.
		res.Committed = true
		return res, nil
	}
	// A candidate exists: read the operator's recorded drops (#4512) and skip
	// them. A read error writes nothing and HOLDS the observed edges (failing
	// toward blocked); the start trigger fails closed on the error.
	dropped, err := s.cfg.CampaignRepo.ListDroppedDependencies(ctx, c.ID)
	if err != nil {
		res.observed = additions
		res.Added = describeAdditions(members, additions, external)
		res.Warnings = append(res.Warnings, "the recorded dependency drops could not be read, so the observed blockers were NOT persisted; they are held in every status response until a refresh records them")
		return res, fmt.Errorf("%w: list dropped dependencies: %w", errDependencyRefreshPersist, err)
	}
	for id, add := range additions {
		kept := campaign.FilterDroppedAdditions(add, dropped[id])
		if len(kept) == 0 {
			delete(additions, id)
			continue
		}
		additions[id] = kept
	}
	if len(additions) == 0 {
		// Every observed edge was dropped by the operator: no write, no row.
		res.Committed = true
		return res, nil
	}
	// Derived from the FILTERED additions only, so a dropped edge never appears
	// in the hold, cycle_members or the audit payload.
	res.observed = additions
	res.CycleMembers = heldCycleMembers(members, additions)
	res.Added = describeAdditions(members, additions, external)

	out, err := s.cfg.CampaignRepo.AppendCampaignItems(ctx, campaign.AppendCampaignItemsParams{
		CampaignID:      c.ID,
		AddDependencies: additions,
		// Never admitted here: AllowExternal only governs NEW items, and a
		// refresh appends none. External edges on existing members are HELD.
		AllowExternal: false,
		Record: func(rctx context.Context, out campaign.AppendOutcome) error {
			if len(out.Added) == 0 {
				return nil // every target started under the lock: nothing written
			}
			added := make([]map[string]any, 0, len(out.Added))
			recorded := make(map[uuid.UUID][]string, len(out.Added))
			for _, a := range out.Added {
				recorded[a.ItemID] = a.Refs
				ext := []string{}
				for _, ref := range a.Refs {
					if containsRef(external[a.IssueRef], ref) {
						ext = append(ext, ref)
					}
				}
				added = append(added, map[string]any{"issue_ref": a.IssueRef, "refs": a.Refs, "external": ext})
			}
			return s.appendCampaignAuditStrict(rctx, categoryCampaignDependenciesRefreshed, map[string]any{
				"campaign_id":     c.ID.String(),
				"repo":            c.Repo,
				"trigger":         opts.trigger,
				"added":           added,
				"skipped_started": nonNilStrings(out.SkippedStarted),
				"unparsable":      nonNilStrings(res.Unparsable),
				// From what is being written, not the pre-write additions: an
				// edge the under-lock filter skipped closes no reported cycle.
				"cycle_members": nonNilStrings(heldCycleMembers(members, recorded)),
			})
		},
	})
	if err != nil {
		if errors.Is(err, campaign.ErrAppendUnrecorded) {
			res.Warnings = append(res.Warnings, "the "+categoryCampaignDependenciesRefreshed+" audit row could not be written, so the observed blockers were NOT persisted; they are held in every status response until a refresh records them")
			return res, fmt.Errorf("%w: %w", errDependencyRefreshUnrecorded, err)
		}
		res.Warnings = append(res.Warnings, "the observed blockers could not be written; they are held in every status response until a refresh records them")
		return res, fmt.Errorf("%w: %w", errDependencyRefreshPersist, err)
	}
	res.Committed = true
	res.SkippedStarted = out.SkippedStarted
	// Re-describe from what was actually written, after EVERY append: an item
	// that started, or an edge the adapter's under-lock dropped-edge filter
	// skipped, is never reported as added, held or on a cycle.
	applied := make(map[uuid.UUID][]string, len(out.Added))
	for _, a := range out.Added {
		applied[a.ItemID] = a.Refs
	}
	res.observed = applied
	res.CycleMembers = heldCycleMembers(members, applied)
	res.Added = describeAdditions(members, applied, external)
	return res, nil
}

// holdObservedEdges returns items with every uncommitted observed addition
// merged into its depends_on (a copy; the inputs are not mutated), so a
// lenient caller whose write failed still reports a newly blocked item as
// HELD rather than eligible. Started items are left as persisted.
func holdObservedEdges(items []*campaign.Item, res *dependencyRefreshResult) []*campaign.Item {
	if res == nil || res.Committed || len(res.observed) == 0 {
		return items
	}
	out := make([]*campaign.Item, 0, len(items))
	for _, it := range items {
		add := res.observed[it.ID]
		if len(add) == 0 || it.RunID != nil ||
			(it.State != campaign.ItemStatePending && it.State != campaign.ItemStateBlocked) {
			out = append(out, it)
			continue
		}
		cp := *it
		cp.DependsOn = campaign.MergeDependsOn(it.DependsOn, add)
		out = append(out, &cp)
	}
	return out
}

// heldCycleMembers names the members that sit on a depends_on cycle once the
// additions are merged: a cycle closed by tracker edges is HELD (its items
// stay blocked), and reported so an operator can break it.
func heldCycleMembers(members map[string]*campaign.Item, additions map[uuid.UUID][]string) []string {
	graph := make(map[string][]string, len(members))
	for ref, it := range members {
		graph[ref] = campaign.MergeDependsOn(it.DependsOn, additions[it.ID])
	}
	var onCycle []string
	for ref := range graph {
		seen := map[string]bool{}
		stack := append([]string{}, graph[ref]...)
		for len(stack) > 0 {
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if n == ref {
				onCycle = append(onCycle, ref)
				break
			}
			if seen[n] {
				continue
			}
			seen[n] = true
			stack = append(stack, graph[n]...)
		}
	}
	sort.Strings(onCycle)
	return onCycle
}

func describeAdditions(members map[string]*campaign.Item, additions map[uuid.UUID][]string, external map[string][]string) []dependencyRefreshAddition {
	var out []dependencyRefreshAddition
	for ref, it := range members {
		add := additions[it.ID]
		if len(add) == 0 {
			continue
		}
		var ext []string
		for _, r := range add {
			if containsRef(external[ref], r) {
				ext = append(ext, r)
			}
		}
		out = append(out, dependencyRefreshAddition{IssueRef: ref, Refs: add, External: ext})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].IssueRef < out[j].IssueRef })
	return out
}

func issueRefString(n int) string { return fmt.Sprintf("issue:%d", n) }
