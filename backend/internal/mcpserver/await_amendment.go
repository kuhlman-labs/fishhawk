package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

const amendmentPriorityInterval = suggestedReviewPollIntervalSeconds * time.Second

// One probe per wait. Only the search touches refusal and workspace state.
// The handler starts another search only after receiving the previous result.
type amendmentProbe struct {
	r                         *runResolver
	anchor                    uuid.UUID
	wg                        sync.WaitGroup
	nextSearch, nextWorkspace time.Time
	refused                   bool
}

type amendmentHit struct {
	row        *ScopeAmendmentItem
	campaign   *campaignPendingAmendment
	campaignID string
}

type amendmentOutput struct {
	PendingAmendment           *ScopeAmendmentItem `json:"pending_amendment,omitempty" jsonschema:"full filing request on amendment_pending"`
	PendingAmendmentRunID      string              `json:"pending_amendment_run_id,omitempty" jsonschema:"filing run to use for the decision"`
	PendingAmendmentCampaignID string              `json:"pending_amendment_campaign_id,omitempty" jsonschema:"campaign ID only on a campaign release"`
	PendingAmendmentIssueRef   string              `json:"pending_amendment_issue_ref,omitempty" jsonschema:"campaign issue only on a campaign release"`
	NextStep                   *SuggestedAction    `json:"next_step,omitempty" jsonschema:"decide the pending amendment on its filing run and re-arm the wait"`
}

func (h *amendmentHit) output(awaited string, anchor uuid.UUID) (amendmentOutput, string) {
	a := h.row
	out := amendmentOutput{PendingAmendment: a, PendingAmendmentRunID: a.RunID}
	if h.campaign != nil {
		out.PendingAmendmentCampaignID = h.campaignID
		out.PendingAmendmentIssueRef = h.campaign.IssueRef
		out.NextStep = campaignAmendmentNextStep(h.campaign)
		return out, campaignAmendmentMessage(h.campaign, h.campaignID, awaited)
	}
	source := "Workspace run"
	if a.RunID == anchor.String() {
		source = "The awaited run"
	}
	out.NextStep = &SuggestedAction{
		Action:       "fishhawk_decide_scope_amendment",
		Params:       map[string]string{"run_id": a.RunID, "amendment_id": a.ID},
		Precondition: "the filing run still has this pending scope amendment",
		Consumes:     "none",
		Reason:       "the filing agent may be blocked for up to " + amendmentPollWindowText(),
	}
	return out, fmt.Sprintf("%s %s filed scope amendment %s for %s. Reason: %s. %s is still outstanding. Decide promptly with fishhawk_decide_scope_amendment on the filing run within the %s poll window, then re-arm this wait.", source, a.RunID, a.ID, amendmentPathList(a), a.Reason, awaited, amendmentPollWindowText())
}

// Timer delivery can lag the clock, including while a transport returns bytes.
func waitExpired(ctx context.Context) bool {
	d, ok := ctx.Deadline()
	return ctx.Err() != nil || ok && !time.Now().Before(d)
}

func awaitChild(ctx context.Context, limit time.Duration, divisor int) (context.Context, context.CancelFunc) {
	d, _ := ctx.Deadline()
	return context.WithTimeout(ctx, min(limit, time.Until(d)/time.Duration(divisor)))
}

// start returns a disabled select arm during cooldown. Sending the result
// publishes the updated cadence before the handler can start another search.
func (p *amendmentProbe) start(ctx context.Context) <-chan *amendmentHit {
	if time.Now().Before(p.nextSearch) || waitExpired(ctx) {
		return nil
	}
	ready := make(chan *amendmentHit, 1)
	p.wg.Go(func() {
		hit := p.search(ctx)
		p.nextSearch = time.Now().Add(amendmentPriorityInterval)
		select {
		case ready <- hit:
		case <-ctx.Done():
		}
	})
	return ready
}

type amendmentKey struct{ runID, stageID, id uuid.UUID }

func parseAmendmentKey(runID, stageID, id string) (amendmentKey, bool) {
	// Keep canonical IDs through lookup and decision.
	r, errR := uuid.Parse(runID)
	s, errS := uuid.Parse(stageID)
	a, errA := uuid.Parse(id)
	return amendmentKey{r, s, a}, errR == nil && errS == nil && errA == nil && r != uuid.Nil && s != uuid.Nil && a != uuid.Nil
}

func pendingKey(a *ScopeAmendmentItem) (amendmentKey, bool) {
	if a.Status != "pending" || len(a.Paths) == 0 || strings.TrimSpace(a.Reason) == "" || strings.TrimSpace(a.RequestedAt) == "" {
		return amendmentKey{}, false
	}
	for _, path := range a.Paths {
		if strings.TrimSpace(path.Path) == "" || (path.Operation != "modify" && path.Operation != "create") {
			return amendmentKey{}, false
		}
	}
	key, ok := parseAmendmentKey(a.RunID, a.StageID, a.ID)
	if ok {
		a.RunID, a.StageID, a.ID = key.runID.String(), key.stageID.String(), key.id.String()
	}
	return key, ok
}

// Missing or unknown states give no evidence of life. Only the awaited
// run can itself be unblocked by the decision or held by a live slot waiter.
// Peers follow the campaign's strict decision_live semantics.
func filingStageLive(st Stage, own bool) bool {
	state := run.StageState(st.State)
	switch state {
	case run.StageStatePending, run.StageStateDispatched, run.StageStateRunning, run.StageStateAwaitingDeployment:
		return true
	case run.StageStateAwaitingScopeDecision:
		return own
	case run.StageStateAwaitingHostDispatch:
		return own && stageWaitHeldForSlot(&RunStageWait{State: st.State, Terminal: state.IsSettled(), Concurrency: st.Concurrency})
	}
	return false
}

// A nil wanted set selects the first live own row in server order. For a
// peer, index all matching rows so interleaved keys retain attention order.
func (p *amendmentProbe) filingRows(ctx context.Context, id uuid.UUID, wanted map[amendmentKey]bool) map[amendmentKey]*ScopeAmendmentItem {
	if waitExpired(ctx) {
		return nil
	}
	child, cancel := awaitChild(ctx, 5*time.Second, 3)
	rows, err := p.r.api.ListScopeAmendments(child, id)
	expired := waitExpired(child)
	cancel()
	if err != nil || expired {
		return nil
	}
	var keys []amendmentKey
	matches := make(map[amendmentKey]*ScopeAmendmentItem)
	for i := range rows {
		key, ok := pendingKey(&rows[i])
		if ok && key.runID == id && (wanted == nil || wanted[key]) {
			keys = append(keys, key)
			matches[key] = &rows[i]
		}
	}
	if len(keys) == 0 || waitExpired(ctx) {
		return nil
	}
	child, cancel = awaitChild(ctx, 5*time.Second, 3)
	stages, err := p.r.api.ListRunStages(child, id)
	expired = waitExpired(child)
	cancel()
	if err != nil || expired {
		return nil
	}
	live := map[string]bool{}
	for _, st := range stages {
		if st.RunID == id.String() && filingStageLive(st, wanted == nil) {
			live[st.ID] = true
		}
	}
	for _, key := range keys {
		if !live[key.stageID.String()] {
			delete(matches, key)
			continue
		}
		if wanted == nil {
			return map[amendmentKey]*ScopeAmendmentItem{key: matches[key]}
		}
	}
	return matches
}

// A refusal invalidates the entire page, even after later transient errors.
// Only a well-formed 200 for this anchor can clear it. Accumulate exclusions
// across refreshes so a settled campaign row cannot reappear via attention.
func (p *amendmentProbe) priority(ctx context.Context, classified map[uuid.UUID]bool) (hit *amendmentHit, workspace bool) {
	for _, row := range p.filingRows(ctx, p.anchor, nil) {
		return &amendmentHit{row: row}, false
	}
	if p.r.runBoundToken || waitExpired(ctx) {
		return nil, false
	}
	child, cancel := awaitChild(ctx, 5*time.Second, 3)
	page, status, err := p.r.api.readCampaignAmendments(child, p.anchor)
	expired := waitExpired(child)
	cancel()
	switch {
	case status >= 400 && status < 500:
		p.refused = true
		return nil, false
	case status == 0 || status >= 500 && status < 600 || expired:
		return nil, !p.refused
	case status != http.StatusOK || err != nil || page.RunID != p.anchor.String() || page.Items == nil:
		return nil, false
	case page.CampaignID == nil && len(page.Items) != 0:
		return nil, false
	case page.CampaignID != nil && (len(*page.CampaignID) != 36 || uuid.Validate(*page.CampaignID) != nil):
		return nil, false
	}
	p.refused = false
	for _, e := range page.Items {
		if id, err := uuid.Parse(e.Amendment.ID); err == nil {
			classified[id] = true
		}
	}
	entry, cid := selectCampaignAmendment(page, func(e *campaignPendingAmendment) bool {
		key, ok := pendingKey(&e.Amendment)
		return !ok || key.runID == p.anchor
	})
	if entry != nil {
		return &amendmentHit{row: &entry.Amendment, campaign: entry, campaignID: cid}, false
	}
	return nil, true
}

type amendmentAttention struct {
	Items []struct {
		Kind        string `json:"kind"`
		RunID       string `json:"run_id"`
		StageID     string `json:"stage_id"`
		AmendmentID string `json:"amendment_id"`
	} `json:"items"`
	Truncated bool       `json:"truncated"`
	Degraded  []struct{} `json:"degraded"`
}

type filingRead struct {
	wanted map[amendmentKey]bool
	ready  chan struct{}
	rows   map[amendmentKey]*ScopeAmendmentItem
}

func (p *amendmentProbe) search(ctx context.Context) *amendmentHit {
	classified := map[uuid.UUID]bool{}
	hit, allowed := p.priority(ctx, classified)
	if !allowed || time.Now().Before(p.nextWorkspace) || waitExpired(ctx) {
		return hit
	}
	lastCheck := time.Now()
	defer func() { p.nextWorkspace = time.Now().Add(time.Minute) }()
	var page amendmentAttention
	child, cancel := awaitChild(ctx, 10*time.Second, 3)
	err := p.r.api.do(child, http.MethodGet, "/v0/attention?limit=500", nil, &page)
	expired := waitExpired(child)
	cancel()
	if err != nil || expired {
		return nil
	}
	// Even degraded and truncated pages supply usable keys, never decision data.
	reads := map[uuid.UUID]*filingRead{}
	var keys []amendmentKey
	for _, item := range page.Items {
		key, ok := parseAmendmentKey(item.RunID, item.StageID, item.AmendmentID)
		if item.Kind != "scope_amendment" || !ok || key.runID == p.anchor || classified[key.id] {
			continue
		}
		if reads[key.runID] == nil {
			reads[key.runID] = &filingRead{wanted: map[amendmentKey]bool{}}
		}
		reads[key.runID].wanted[key] = true
		keys = append(keys, key)
	}
	// Each batch starts with a new run. Consuming its first key frees a
	// reader slot for a priority refresh even if seven later runs still stall.
	batch, stop := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		stop()
		workers.Wait()
	}()
	for len(keys) > 0 && !waitExpired(batch) {
		end, launched := 0, 0
		for _, key := range keys {
			read := reads[key.runID]
			if read.ready == nil {
				if launched == 8 {
					break
				}
				read.ready = make(chan struct{})
				workers.Go(func() {
					defer close(read.ready)
					read.rows = p.filingRows(batch, key.runID, read.wanted)
				})
				launched++
			}
			end++
		}
		refreshed := false
		for _, key := range keys[:end] {
			read := reads[key.runID]
			select {
			case <-batch.Done():
				return nil
			case <-read.ready:
			}
			row := read.rows[key]
			if row == nil || classified[key.id] {
				continue
			}
			if !refreshed {
				hit, allowed = p.priority(batch, classified)
				if !allowed {
					return hit
				}
				lastCheck = time.Now()
				refreshed = true
			}
			if !classified[key.id] {
				return &amendmentHit{row: row}
			}
		}
		if !refreshed && time.Since(lastCheck) >= amendmentPriorityInterval {
			hit, allowed = p.priority(batch, classified)
			if !allowed {
				return hit
			}
			lastCheck = time.Now()
		}
		keys = keys[end:]
	}
	return nil
}
