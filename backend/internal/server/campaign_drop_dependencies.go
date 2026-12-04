package server

// campaign_drop_dependencies.go is the campaign edge-drop verb (E86.95 /
// #4512): POST /v0/campaigns/{campaign_id}/drop-dependencies, an explicit,
// audited, operator-only release of named held depends_on edges from one
// not-yet-started item.
//
// The caller names the item and the exact refs to drop. Each ref must already
// be held, and each is classified (campaign.ClassifyDrop) as external (a
// non-member) or cancelled_member (a member that is cancelled or failed). An
// edge onto any other member is refused, with no override. The repository
// re-validates under its row locks, records the drop
// (campaign_item_dropped_dependencies) so the monotone dependency refresh never
// re-adds it, and calls the strict campaign_dependencies_dropped recorder
// before commit: an unrecordable drop writes nothing.
//
// Refusal ladder (each refusal writes nothing): 503 campaign_repo_unconfigured;
// 401/403 write:campaigns; 403 run_token_forbidden for a run-bound token;
// 400 campaign_id; 400 body; 400 field validation; 422 ref normalization;
// 404 campaign; account and repo visibility; 409 campaign_terminal; 404 item;
// the pre-lock ValidateDropTarget and ClassifyDrop; then the repository call.
// Every campaign-package error, from the pre-lock checks or the repository,
// goes through mapDropError.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt"
)

// Bounds on the drop request body.
const (
	maxDropDependencyRefs = 50
	maxDropReasonBytes    = 1000
)

// dropCampaignDependenciesRequest is the strict request body.
type dropCampaignDependenciesRequest struct {
	Item   string   `json:"item"`
	Refs   []string `json:"refs"`
	Reason string   `json:"reason,omitempty"`
}

// dropCampaignDependenciesResponse is the 200 body. Eligibility is the item's
// bucket in campaign.NextEligible after the drop (eligible, human_led, blocked,
// or the item's state when it is in none of those); RemainingBlockers are the
// item's depends_on refs that are still unsatisfied.
type dropCampaignDependenciesResponse struct {
	Campaign          campaignResponse             `json:"campaign"`
	Item              campaignItemResponse         `json:"item"`
	Dropped           []campaign.DroppedDependency `json:"dropped"`
	Eligibility       string                       `json:"eligibility"`
	RemainingBlockers []string                     `json:"remaining_blockers"`
}

// handleDropCampaignDependencies implements
// POST /v0/campaigns/{campaign_id}/drop-dependencies.
func (s *Server) handleDropCampaignDependencies(w http.ResponseWriter, r *http.Request) {
	if s.cfg.CampaignRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "campaign_repo_unconfigured",
			"campaigns endpoint requires a configured campaign repository", nil)
		return
	}
	if !s.requireWriteScope(w, r, "write:campaigns") {
		return
	}
	// Dropping an edge releases an item to dispatch: an operator act. A
	// run-bound (mcp:run:*) token is refused even when it holds
	// write:campaigns, before any read.
	ident := IdentityFrom(r.Context())
	if isRunBoundSubject(ident.Subject) {
		s.writeError(w, r, http.StatusForbidden, "run_token_forbidden",
			"a run-bound agent token may not drop campaign dependencies; releasing a held edge is an operator action", nil)
		return
	}
	id, err := uuid.Parse(r.PathValue("campaign_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"campaign_id must be a valid UUID",
			map[string]any{"field": "campaign_id", "got": r.PathValue("campaign_id")})
		return
	}
	var req dropCampaignDependenciesRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body is not valid JSON or contains unknown fields",
			map[string]any{"error": err.Error()})
		return
	}
	if req.Item == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"item must name the campaign item whose edges to drop", map[string]any{"field": "item"})
		return
	}
	if len(req.Refs) == 0 || len(req.Refs) > maxDropDependencyRefs {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"refs must name between 1 and "+strconv.Itoa(maxDropDependencyRefs)+" held depends_on refs",
			map[string]any{"field": "refs", "got": len(req.Refs)})
		return
	}
	if len(req.Reason) > maxDropReasonBytes {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"reason must be at most "+strconv.Itoa(maxDropReasonBytes)+" bytes",
			map[string]any{"field": "reason", "got": len(req.Reason)})
		return
	}
	itemRef, ok := s.normalizeDropRef(w, r, req.Item, "item")
	if !ok {
		return
	}
	refs := make([]string, 0, len(req.Refs))
	seen := make(map[string]bool, len(req.Refs))
	for _, raw := range req.Refs {
		ref, ok := s.normalizeDropRef(w, r, raw, "refs")
		if !ok {
			return
		}
		if seen[ref] {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"refs must not name the same issue twice",
				map[string]any{"field": "refs", "duplicate": ref})
			return
		}
		seen[ref] = true
		refs = append(refs, ref)
	}

	c, err := s.cfg.CampaignRepo.GetCampaign(r.Context(), id)
	if err != nil {
		if errors.Is(err, campaign.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "campaign_not_found",
				"no campaign with that id", map[string]any{"campaign_id": id.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get campaign failed", map[string]any{"campaign_id": id.String(), internalCauseKey: err.Error()})
		return
	}
	if !s.enforceCampaignAccount(w, r, id) {
		return
	}
	if !s.enforceRepoVisibility(w, r, c.Repo) {
		return
	}
	if c.State.IsTerminal() {
		s.writeCampaignSourceRefusal(w, r, mapDropError(c.ID, itemRef,
			campaign.InvalidTransitionError{Kind: "campaign", From: string(c.State), To: "drop_dependencies"}))
		return
	}
	items, err := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(r.Context(), c.ID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"list campaign items failed", map[string]any{"campaign_id": c.ID.String(), internalCauseKey: err.Error()})
		return
	}
	var item *campaign.Item
	for _, it := range items {
		if it.IssueRef == itemRef {
			item = it
			break
		}
	}
	if item == nil {
		s.writeCampaignSourceRefusal(w, r, mapDropError(c.ID, itemRef, campaign.ErrCampaignItemNotFound))
		return
	}
	// Pre-lock checks: a clean refusal without a transaction. The repository
	// re-runs both over the LOCKED rows.
	if err := campaign.ValidateDropTarget(item); err != nil {
		s.writeCampaignSourceRefusal(w, r, mapDropError(c.ID, itemRef, err))
		return
	}
	if _, err := campaign.ClassifyDrop(item, items, refs); err != nil {
		s.writeCampaignSourceRefusal(w, r, mapDropError(c.ID, itemRef, err))
		return
	}

	out, err := s.cfg.CampaignRepo.DropCampaignItemDependencies(r.Context(), campaign.DropCampaignItemDependenciesParams{
		CampaignID: c.ID,
		ItemID:     item.ID,
		Refs:       refs,
		DroppedAt:  s.nowFunc().UTC(),
		Record:     s.campaignDependenciesDroppedRecorder(c, req.Reason),
	})
	if err != nil {
		s.writeCampaignSourceRefusal(w, r, mapDropError(c.ID, itemRef, err))
		return
	}

	// Committed. Re-list, re-derive (a released item may lift an
	// awaiting_human campaign) and report the item's eligibility. A failed
	// re-list never fails the request: the drop is committed, so the answer is
	// computed on the pre-drop list with the post-drop item substituted.
	view := make([]*campaign.Item, 0, len(items))
	if relisted, lerr := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(r.Context(), c.ID); lerr == nil {
		s.deriveCampaignAfterChange(r.Context(), c, relisted)
		view = relisted
	} else {
		for _, it := range items {
			if it.ID == out.Item.ID {
				view = append(view, out.Item)
				continue
			}
			view = append(view, it)
		}
	}
	post := out.Item
	for _, it := range view {
		if it.ID == out.Item.ID {
			post = it
			break
		}
	}
	fresh := c
	if fc, ferr := s.cfg.CampaignRepo.GetCampaign(r.Context(), c.ID); ferr == nil {
		fresh = fc
	}
	dropped := out.Dropped
	if dropped == nil {
		dropped = []campaign.DroppedDependency{}
	}
	s.writeJSON(w, r, http.StatusOK, dropCampaignDependenciesResponse{
		Campaign:          toCampaignResponse(fresh),
		Item:              toCampaignItemResponse(post),
		Dropped:           dropped,
		Eligibility:       dropEligibility(campaign.NextEligible(view), post),
		RemainingBlockers: remainingBlockers(view, post),
	})
}

// normalizeDropRef parses one issue reference to its canonical issue:N form,
// writing 422 campaign_item_ref_invalid on a malformed ref.
func (s *Server) normalizeDropRef(w http.ResponseWriter, r *http.Request, raw, field string) (string, bool) {
	n, err := workmgmt.ParseIssueRef(raw)
	if err != nil {
		s.writeError(w, r, http.StatusUnprocessableEntity, "campaign_item_ref_invalid",
			fmt.Sprintf("%s ref %q is not a valid issue reference", field, raw),
			map[string]any{"field": field, "ref": raw})
		return "", false
	}
	return "issue:" + strconv.Itoa(n), true
}

// campaignDependenciesDroppedRecorder is the drop's record-before-commit
// callback: one strict campaign_dependencies_dropped row on the global chain.
// A failure rolls the drop back (ErrDropUnrecorded).
func (s *Server) campaignDependenciesDroppedRecorder(c *campaign.Campaign, reason string) func(context.Context, campaign.DropOutcome) error {
	return func(rctx context.Context, out campaign.DropOutcome) error {
		after := []string{}
		itemID, issueRef := "", ""
		if out.Item != nil {
			after = nonNilStrings(out.Item.DependsOn)
			itemID, issueRef = out.Item.ID.String(), out.Item.IssueRef
		}
		dropped := out.Dropped
		if dropped == nil {
			dropped = []campaign.DroppedDependency{}
		}
		payload := map[string]any{
			"campaign_id":       c.ID.String(),
			"repo":              c.Repo,
			"item_id":           itemID,
			"issue_ref":         issueRef,
			"dropped":           dropped,
			"depends_on_before": nonNilStrings(out.DependsOnBefore),
			"depends_on_after":  after,
			"reason":            reason,
			"actor":             IdentityFrom(rctx).Subject,
		}
		return s.appendCampaignAuditStrict(rctx, categoryCampaignDependenciesDropped, payload)
	}
}

// mapDropError is the COMPLETE drop error map, shared by the pre-lock checks
// and the repository's errors. Only an error that wraps none of the drop
// sentinels is a 500, and its cause never reaches the body: it rides the
// internalCauseKey channel, which writeError strips from the response and
// folds into the server-side log record.
func mapDropError(campaignID uuid.UUID, issueRef string, err error) *campaignSourceRefusal {
	base := func() map[string]any {
		return map[string]any{"campaign_id": campaignID.String(), "issue_ref": issueRef}
	}
	var (
		notDroppable *campaign.ItemNotDroppableError
		notHeld      *campaign.DependencyNotHeldError
		unsafe       *campaign.UnsafeDependencyDropError
		invalid      campaign.InvalidTransitionError
	)
	switch {
	case errors.Is(err, campaign.ErrDropUnrecorded):
		d := base()
		d[internalCauseKey] = err.Error()
		return &campaignSourceRefusal{Status: http.StatusServiceUnavailable, Code: "campaign_audit_unavailable",
			Message: "the " + categoryCampaignDependenciesDropped + " audit row could not be written, so nothing was dropped; retry shortly",
			Details: d}
	case errors.Is(err, campaign.ErrItemNotDroppable):
		d := base()
		if errors.As(err, &notDroppable) {
			d["state"] = string(notDroppable.State)
			d["linked"] = notDroppable.Linked
		}
		return &campaignSourceRefusal{Status: http.StatusConflict, Code: "campaign_item_started",
			Message: "the item has started (it is not pending or blocked, or it carries a run); its dependencies are no longer the gate and cannot be dropped",
			Details: d}
	case errors.Is(err, campaign.ErrDependencyNotHeld):
		d := base()
		if errors.As(err, &notHeld) {
			d["refs"] = nonNilStrings(notHeld.Refs)
			d["depends_on"] = nonNilStrings(notHeld.DependsOn)
		}
		return &campaignSourceRefusal{Status: http.StatusUnprocessableEntity, Code: "campaign_dependency_not_held",
			Message: "a ref to drop is not in the item's persisted depends_on; only a held edge can be dropped",
			Details: d}
	case errors.Is(err, campaign.ErrUnsafeDependencyDrop):
		d := base()
		targets := []campaign.UnsafeDropTarget{}
		if errors.As(err, &unsafe) {
			targets = append(targets, unsafe.Targets...)
		}
		d["targets"] = targets
		d["remedy"] = "only an edge onto a non-member or onto a cancelled or failed member can be dropped; wait for the target to succeed, or cancel it first"
		return &campaignSourceRefusal{Status: http.StatusConflict, Code: "campaign_dependency_drop_unsafe",
			Message: "a ref to drop targets a live campaign member; there is no override",
			Details: d}
	case errors.Is(err, campaign.ErrCampaignItemNotFound):
		return &campaignSourceRefusal{Status: http.StatusNotFound, Code: "campaign_item_not_found",
			Message: "the campaign has no item " + issueRef, Details: base()}
	case errors.Is(err, campaign.ErrCampaignNotFound):
		return &campaignSourceRefusal{Status: http.StatusNotFound, Code: "campaign_not_found",
			Message: "no campaign with that id", Details: map[string]any{"campaign_id": campaignID.String()}}
	case errors.As(err, &invalid) && invalid.Kind == "campaign":
		d := map[string]any{"campaign_id": campaignID.String(), "state": invalid.From}
		return &campaignSourceRefusal{Status: http.StatusConflict, Code: "campaign_terminal",
			Message: "the campaign is terminal; its dependencies cannot be dropped", Details: d}
	case errors.Is(err, campaign.ErrInvalidDependencyRef):
		return &campaignSourceRefusal{Status: http.StatusUnprocessableEntity, Code: "campaign_item_ref_invalid",
			Message: "a ref to drop is not a canonical issue reference", Details: base()}
	case errors.Is(err, campaign.ErrDropInvalid):
		return &campaignSourceRefusal{Status: http.StatusBadRequest, Code: "validation_failed",
			Message: "the drop request is invalid (no refs, or a duplicate ref)", Details: base()}
	}
	d := base()
	d[internalCauseKey] = err.Error()
	return &campaignSourceRefusal{Status: http.StatusInternalServerError, Code: "internal_error",
		Message: "drop campaign dependencies failed", Details: d}
}

// dropEligibility names the item's NextEligible bucket after the drop.
func dropEligibility(e campaign.Eligibility, it *campaign.Item) string {
	switch {
	case containsRef(e.Eligible, it.IssueRef):
		return "eligible"
	case containsRef(e.HumanLed, it.IssueRef):
		return "human_led"
	case containsRef(e.Blocked, it.IssueRef):
		return "blocked"
	}
	return string(it.State)
}

// remainingBlockers lists it's depends_on refs whose target has not
// succeeded (an external ref never has), sorted. Never nil.
func remainingBlockers(items []*campaign.Item, it *campaign.Item) []string {
	done := make(map[string]bool, len(items))
	for _, m := range items {
		if m.State == campaign.ItemStateSucceeded {
			done[m.IssueRef] = true
		}
	}
	out := []string{}
	for _, ref := range it.DependsOn {
		if !done[ref] {
			out = append(out, ref)
		}
	}
	sort.Strings(out)
	return out
}
