package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// --- fishhawk_start_campaign (E25.8 / #1447) ---

// StartCampaignInput is the fishhawk_start_campaign tool's input schema. repo is
// required; ONE of epic_ref / items must be present (epic_ref decomposes an epic,
// items assembles a no-epic campaign over an explicit issue list — #2051).
// pause_policy is optional (empty normalizes to pause_campaign server-side).
type StartCampaignInput struct {
	Repo        string `json:"repo" jsonschema:"repo as owner/name (GitHub owner/name or GitLab namespace/project) to assemble the campaign in"`
	EpicRef     string `json:"epic_ref,omitempty" jsonschema:"OPTIONAL the epic reference to decompose into the campaign DAG. It names an epic ISSUE in the campaign's OWN repo, in one of three forms: a bare number (25), #25, or issue:25. A cross-repo ref (owner/name#25) or an unrecognized ref is refused campaign_epic_ref_invalid; a GitLab group-epic ref (group&5, or a /-/epics/N URL) is refused campaign_epic_ref_group_unsupported (group epics are Premium and are not modeled). Omit it and pass items to assemble a no-epic campaign over an explicit issue list instead; one of epic_ref / items is required"`
	PausePolicy string `json:"pause_policy,omitempty" jsonschema:"OPTIONAL pause behavior on a gate hand-off: 'pause_campaign' (block the whole campaign, the default) or 'pause_item' (continue-others). Omit to take the conservative pause_campaign default"`
	// OperatorAgent is the OPTIONAL campaign-level operator_agent override. Typed
	// map[string]any so the MCP SDK's reflection-built tool input schema sees an
	// unconstrained object (the agent passes the operator_agent block as JSON);
	// the backend validates it against spec.OperatorAgent (unknown fields ->
	// 400). When present (including an explicit empty {}) it wins WHOLESALE over
	// each issue-run's workflow operator_agent contract. An explicit {} means the
	// wholesale override with no delegated knobs — page on every action. Omit
	// (nil map) to leave every issue-run on its workflow default.
	OperatorAgent map[string]any `json:"operator_agent,omitempty" jsonschema:"OPTIONAL campaign-level operator_agent delegation override. A JSON object with the operator_agent knobs (may_approve, may_route_fixup, may_waive, may_retry, may_merge, must_page_human, model_policy). When set it REPLACES (wins wholesale over) every issue-run's per-workflow operator_agent contract for the whole campaign — it is never merged. An explicit empty {} is a valid wholesale override with no delegated knobs (page on every action). Omit to leave each issue-run on its workflow default"`
	// Items is the OPTIONAL subset filter (#2003) / no-epic item list (#2051):
	// WITH epic_ref it scopes the campaign to a named subset of the epic's
	// children; WITHOUT epic_ref it is the authoritative issue set the no-epic
	// campaign assembles over.
	Items []string `json:"items,omitempty" jsonschema:"OPTIONAL issue refs (a bare number like '101', '#101', or 'issue:101'). WITH epic_ref: the subset of the epic's children to scope the campaign to — every item must be a child of the epic (a non-child fails campaign_item_not_child); omit to sweep every child. WITHOUT epic_ref: the authoritative issue set a no-epic campaign assembles over, resolving each issue's depends_on directly (#2051). In both modes an included item whose depends_on points at an issue OUTSIDE the set fails campaign_dangling_dependency (that dependency must run within the batch). One of epic_ref / items is required"`
	// GroomingRunID selects the THIRD campaign source (E54.6 / #2238): an
	// approved grooming run whose ratified priority order becomes the campaign
	// queue. Deliberately a RUN ID and nothing more — no board column, no order
	// content, and no pending-order render crosses this surface (ADR-064).
	GroomingRunID string `json:"grooming_run_id,omitempty" jsonschema:"OPTIONAL the UUID of an APPROVED grooming run whose ratified priority order becomes this campaign's queue (#2238). Pass it INSTEAD of epic_ref and items — combining it with either is refused. The backend resolves that run's grooming_report artifact, verifies its plan stage's approval gate was granted, and creates one campaign item per ordered issue in rank order. Refusals you can act on: grooming_run_not_found (wrong id, or a run in another workspace account), grooming_order_not_approved (the report was never ratified, or its gate carries a rejection), grooming_order_absent (that run shipped no grooming report), grooming_order_superseded (a newer approved grooming run exists)"`
	// GroomingOrderLimit caps the batch; GroomingAllowSuperseded acknowledges an
	// order a newer approved run superseded.
	GroomingLimit           int  `json:"grooming_order_limit,omitempty" jsonschema:"OPTIONAL with grooming_run_id: cap the campaign to the top N issues by ratified rank. Omit (or 0) to take every ordered issue in the target repo. The response's grooming_source block reports how many ranked issues the cap omitted, so a truncated batch is never silent"`
	GroomingAllowSuperseded bool `json:"grooming_allow_superseded,omitempty" jsonschema:"OPTIONAL with grooming_run_id: build from this order even though a NEWER approved grooming run — one the backend POSITIVELY IDENTIFIED and names in the refusal — has superseded it. Default false REFUSES that case; prefer grooming the newer run. Set true only when you deliberately want the older ratified order; the choice is recorded in the campaign's durable provenance. It applies to a NAMED superseding run and to NOTHING ELSE: a supersession check that could not prove the order is current (grooming_order_supersession_undetermined) or could not be run at all (grooming_order_supersession_unreadable) is refused whatever this flag says, because an incomplete check names no run to acknowledge"`
	// WorkingDir is the OPTIONAL campaign-level checkout binding (E48.87 /
	// #2527): bound ONCE here, inherited by every item run.
	WorkingDir string `json:"working_dir,omitempty" jsonschema:"absolute path to the checkout this campaign's item runs execute in. Bound ONCE on the campaign so EVERY item run inherits it — pass it here instead of repeating an identical path on every fishhawk_start_campaign_item_run call. YOU, the calling agent, resolve your own checkout (you are running inside one) rather than asking the operator for a path. A non-absolute value is refused. A campaign that binds working_dir but records no runner_kind mints LOCAL item runs. Omit it only if the campaign's item runs are github_actions, or if you intend to pass working_dir per item: a LOCAL item run whose campaign carries no binding and that passes none is refused working_dir_required. Over the HTTP MCP transport the path must resolve inside an operator-configured allowed checkout root (fishhawkd --mcp-allowed-roots / FISHHAWKD_MCP_ALLOWED_ROOTS, fishhawk-mcp --allowed-roots / FISHHAWK_MCP_ALLOWED_ROOTS); a path outside every root — or any path at all when no root is configured — is refused path_outside_allowed_roots."`

	// Provider is the OPTIONAL work-item provider selector (#3645): a
	// forge-neutral override of the repo's conventions-resolved work-item
	// provider for THIS campaign. Deliberately a work-item provider ID and not
	// a github|gitlab `forge` enum — the id space includes `jira`, and `forge`
	// on fishhawk_start_run means which forge HOSTS the repo.
	// RunnerKind is the OPTIONAL campaign-level runner kind (#4485): recorded
	// ONCE here, inherited by every item run. Deliberately NOT defaulted
	// client-side — an omitted value lets the backend resolve it.
	RunnerKind string `json:"runner_kind,omitempty" jsonschema:"OPTIONAL execution backend for this campaign's item runs: 'local', 'github_actions' or 'gitlab_ci'. Recorded on the campaign and inherited by EVERY item run, so you do not repeat it on each fishhawk_start_campaign_item_run call. Bind 'local' here (together with working_dir) for a local campaign. Omit it to record none: item runs then take 'local' when the campaign binds working_dir, else github_actions. An invalid value is refused validation_failed"`

	Provider string `json:"provider,omitempty" jsonschema:"OPTIONAL the work-item provider id to assemble this campaign against: 'github_projects', 'gitlab' or 'jira'. Defaults to the repo's work-management conventions (the .fishhawk/work-management.yaml provider: field, falling back to github_projects). Reach for it when the conventions-resolved provider is not one this deployment has registered — the 501 provider_unimplemented refusal names the registered set, and passing one of those ids here corrects the call in-band with no daemon restart. An unregistered id is refused 400 validation_failed before any forge round-trip. 'gitlab' serves both campaign sources (epic_ref and items) since #3658; only a GitLab Premium group-epic ref is refused campaign_epic_ref_group_unsupported"`
}

// StartCampaignOutput carries the created campaign row.
type StartCampaignOutput struct {
	Campaign Campaign `json:"campaign"`
	// CheckoutWarnings is the checkout-hygiene report on the bound working_dir
	// (#5214), in the campaign wording (checkoutSurfaceCampaign). Advisory and
	// best-effort: it never changes whether the campaign is created.
	CheckoutWarnings []string `json:"checkout_warnings,omitempty" jsonschema:"present only when the bound working_dir is a git checkout that is dirty, has uncommitted .fishhawk/ edits (INVISIBLE to the campaign's runs until committed and pushed to the base branch: they fetch the workflow spec from the forge at workflow_ref, not from the checkout), or whose HEAD is detached, on another branch, or ahead of or behind the remote default branch as last fetched (refs/remotes/origin/HEAD). Advisory: never changes whether the campaign is created. Absent for a clean checkout on its base, a directory that is not a git checkout, or no working_dir"`
}

// campaignCheckoutProbe is the campaign-start verbs' checkout-hygiene probe
// seam (#5214); tests stub it.
var campaignCheckoutProbe = probeCheckout

// --- fishhawk_preview_campaign (#3647) ---

// PreviewCampaignInput is the fishhawk_preview_campaign tool's input schema. It
// mirrors StartCampaignInput's SOURCE fields exactly — repo plus one of
// epic_ref / items / grooming_run_id — and carries NONE of the create-only
// knobs (pause_policy, operator_agent, working_dir): a preview creates nothing,
// so it has nothing to configure.
type PreviewCampaignInput struct {
	Repo    string   `json:"repo" jsonschema:"GitHub repo as owner/name the campaign would be assembled in"`
	EpicRef string   `json:"epic_ref,omitempty" jsonschema:"OPTIONAL the epic reference to decompose into the campaign DAG. It names an epic ISSUE in the campaign's OWN repo, in one of three forms: a bare number (25), #25, or issue:25. A cross-repo ref (owner/name#25) or an unrecognized ref is refused campaign_epic_ref_invalid; a GitLab group-epic ref (group&5, or a /-/epics/N URL) is refused campaign_epic_ref_group_unsupported (group epics are Premium and are not modeled). Omit it and pass items to preview a no-epic campaign over an explicit issue list instead; one of epic_ref / items / grooming_run_id is required"`
	Items   []string `json:"items,omitempty" jsonschema:"OPTIONAL issue refs (a bare number like '101', '#101', or 'issue:101'). WITH epic_ref: the subset of the epic's children to scope the preview to. WITHOUT epic_ref: the authoritative issue set to preview, resolving each issue's depends_on directly. This is the field you iterate: add the refs the previous preview listed in closure_candidates and preview again until valid is true"`
	// GroomingRunID previews an approved grooming run's ratified order, exactly
	// as fishhawk_start_campaign would build from it.
	GroomingRunID           string `json:"grooming_run_id,omitempty" jsonschema:"OPTIONAL the UUID of an APPROVED grooming run whose ratified priority order would become the campaign queue. Pass it INSTEAD of epic_ref and items — combining it with either is refused"`
	GroomingLimit           int    `json:"grooming_order_limit,omitempty" jsonschema:"OPTIONAL with grooming_run_id: cap the previewed batch to the top N issues by ratified rank. Omit (or 0) for every ordered issue. Previewing at several limits is the cheap way to find the smallest dependency-closed prefix"`
	GroomingAllowSuperseded bool   `json:"grooming_allow_superseded,omitempty" jsonschema:"OPTIONAL with grooming_run_id: preview an order a NEWER approved grooming run has superseded. Default false refuses that case, exactly as fishhawk_start_campaign does"`
	// Provider mirrors fishhawk_start_campaign's selector (#3645). It is SOURCE
	// shape, not a create-only knob: it decides which issue tracker the DAG is
	// resolved against, so a preview that could not carry it would report a
	// graph from a different tracker than the start it is the pre-flight for.
	Provider string `json:"provider,omitempty" jsonschema:"OPTIONAL the work-item provider id to assemble this preview against: 'github_projects', 'gitlab' or 'jira'. Pass the SAME value you will pass to fishhawk_start_campaign — a preview resolved against a different provider is not a preview of that start. Defaults to the repo's work-management conventions. An unregistered id is refused 400 validation_failed before any forge round-trip"`
}

// PreviewCampaignOutput carries the preview report.
type PreviewCampaignOutput struct {
	Preview CampaignPreview `json:"preview"`
	// HumanLed rolls up preview.items whose autonomy tier is "low" (#5214),
	// composed MCP-side by previewHumanLed. It mirrors the campaign engine's
	// diversion (an Autonomy=="low" item is never Eligible), so the operator
	// sees before the start which items no agent will ever run, where each sits
	// in the queue, which in-set items wait behind it, and what to do (#5221).
	// It is the ONE human-led surface: the backend preview report carries none.
	HumanLed []previewHumanLedItem `json:"human_led,omitempty" jsonschema:"one entry per preview item whose autonomy tier is low (human-led), in item order. The campaign will NEVER agent-start them while they stay low: once its dependencies are satisfied, fishhawk_start_campaign_item_run refuses such an item with item_human_led, so a human leads it out of band (the tier is re-read from the issue's autonomy label on every fishhawk_get_campaign_status poll, so a relabel changes it). Each entry carries issue_ref, position (its zero-based queue position, the same value as preview.items[].position), blocked_dependents (the in-set items that transitively depend on it and so wait until it completes) and a remedy. On a grooming_run_id preview the remedy for position N > 0 is grooming_order_limit=N, which keeps only the N items ranked above it; an item at position 0 heads the order and no grooming_order_limit can exclude it (0 means no cap), so lead it by hand first or preview an explicit items list without it and its blocked_dependents. Composed from preview.items[].autonomy and depends_on; absent when no item is autonomy:low"`
}

// previewHumanLedItem is one autonomy:low item in the preview's human_led
// block (#5221). Unexported (FIELDS exported for JSON) so it stays off the
// frozen MCP export surface, like campaignPreviewEdge.
type previewHumanLedItem struct {
	IssueRef          string   `json:"issue_ref" jsonschema:"the human-led item, as issue:N"`
	Position          int      `json:"position" jsonschema:"the item's zero-based queue position (preview.items[].position)"`
	BlockedDependents []string `json:"blocked_dependents" jsonschema:"the in-set items that depend on this one directly or transitively, sorted by position; they wait until it completes. Always an array, empty when nothing depends on it"`
	Remedy            string   `json:"remedy" jsonschema:"what to do about this item, by source and position"`
}

// previewHumanLedRemedyLead opens every human_led remedy: the campaign
// consequence, then the two ways out.
const previewHumanLedRemedyLead = "the campaign never agent-starts this item while it stays autonomy:low " +
	"(fishhawk_start_campaign_item_run refuses it with item_human_led), its blocked_dependents wait until it completes, " +
	"and independent items still run. A human leads it out of band, or relabel it autonomy:medium only if an agent may author it. "

// previewHumanLed returns one entry per item whose autonomy tier is exactly
// "low" — the same predicate the campaign engine uses to divert a
// deps-satisfied item to HumanLed (campaign.NextEligible) — with its position,
// its transitive in-set dependents and a source-specific remedy. grooming is
// true for a grooming_run_id preview. nil when there are none, so the
// omitempty field is absent.
func previewHumanLed(items []CampaignPreviewItem, grooming bool) []previewHumanLedItem {
	position := make(map[string]int, len(items))
	for _, it := range items {
		position[it.IssueRef] = it.Position
	}
	// dependents[x] are the items whose depends_on names x. preview.items
	// carry in-set edges only, and the walk starts from an item, so an
	// out-of-set target is never reached.
	dependents := make(map[string][]string, len(items))
	for _, it := range items {
		for _, dep := range it.DependsOn {
			dependents[dep] = append(dependents[dep], it.IssueRef)
		}
	}
	var out []previewHumanLedItem
	for _, it := range items {
		if it.Autonomy == "low" {
			out = append(out, previewHumanLedItem{
				IssueRef:          it.IssueRef,
				Position:          it.Position,
				BlockedDependents: previewBlockedDependents(it.IssueRef, dependents, position),
				Remedy:            previewHumanLedRemedy(it.Position, grooming),
			})
		}
	}
	return out
}

// previewBlockedDependents is a visited-set BFS from root along the reverse
// depends_on edges. The visited set (seeded with root) excludes the item itself
// and terminates on a cycle. The result is sorted by position, then ref, and is
// never nil, so the wire carries [] rather than null.
func previewBlockedDependents(root string, dependents map[string][]string, position map[string]int) []string {
	out := []string{}
	visited := map[string]bool{root: true}
	queue := []string{root}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, d := range dependents[cur] {
			if visited[d] {
				continue
			}
			visited[d] = true
			out = append(out, d)
			queue = append(queue, d)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if position[out[i]] != position[out[j]] {
			return position[out[i]] < position[out[j]]
		}
		return out[i] < out[j]
	})
	return out
}

// previewHumanLedRemedy renders a human_led entry's remedy. position is the
// item's zero-based queue position; grooming is true for a grooming_run_id
// preview. grooming_order_limit=N keeps the top N ranked items, and 0 means no
// cap, so an item at position 0 cannot be excluded by any limit.
func previewHumanLedRemedy(position int, grooming bool) string {
	if !grooming {
		return previewHumanLedRemedyLead + "To start the campaign without it, preview an items list that names the other items " +
			"explicitly without it AND without its blocked_dependents: dropping only this item leaves them dangling."
	}
	if position == 0 {
		return previewHumanLedRemedyLead + "It heads the ratified grooming order, so no grooming_order_limit can exclude it " +
			"(0 means no cap): lead it by hand first, or preview the rest as an explicit items list without it and its blocked_dependents."
	}
	return previewHumanLedRemedyLead + fmt.Sprintf("To start the campaign without it, re-preview with grooming_order_limit=%d: "+
		"that keeps only the %d items ranked above it (positions are zero-based) and drops it and everything ranked below; "+
		"re-preview to confirm the set stays valid.", position, position)
}

// GetCampaignStatusInput is the fishhawk_get_campaign_status tool's input.
type GetCampaignStatusInput struct {
	CampaignID string `json:"campaign_id" jsonschema:"the campaign UUID (from fishhawk_start_campaign)"`
}

// GetCampaignStatusOutput is the campaign rollup surface: the campaign + items +
// readiness rollup + the server-computed next_action, PLUS next_actions — the
// MCP classifier's mapping of that next_action onto a legal operator action so
// the agent never reads an unclassified campaign state.
type GetCampaignStatusOutput struct {
	Campaign    Campaign           `json:"campaign"`
	Items       []CampaignItem     `json:"items"`
	Rollup      CampaignRollup     `json:"rollup"`
	NextAction  CampaignNextAction `json:"next_action" jsonschema:"the server-computed next step distilled from the rollup: action is one of attention, resume, start_run, attend_human_led, wait, complete, closed. 'closed' means the CAMPAIGN itself went terminal with an issue still unfinished — no campaign verb applies, so drive that issue standalone with fishhawk_start_run"`
	NextActions *NextActions       `json:"next_actions,omitempty" jsonschema:"the MCP classifier's mapping of next_action onto a legal operator action (the tool to call, its precondition, what it consumes, and a one-line reason). Non-empty for every non-complete campaign; nil-actions on a complete campaign. Display-only"`
	// AcceptanceSlot is the additive, best-effort acceptance-slot visibility block
	// (E48.71 / #2503): acceptance validates against ONE shared preview slot, so a
	// campaign serializes on it. Present only when at least one item is at or near
	// the acceptance gate (a campaign nowhere near acceptance issues no probe and
	// omits the block).
	AcceptanceSlot *AcceptanceSlot `json:"acceptance_slot,omitempty" jsonschema:"present only when at least one campaign item is at or near the acceptance gate: names the shared preview slot's resolved host, its live state (free/held/unverifiable), the item holding it, and the items serialized behind it. Observability only — no host mutation"`
	// ScopeOverlap is the additive, best-effort cross-run scope-overlap block
	// (E83.60 / #4118): for each in-flight item, the OTHER in-flight items whose
	// runs share files with it. Composed MCP-side from one live scope-overlap
	// read per item (capped). Nil when no item is in flight.
	ScopeOverlap *campaignScopeOverlap `json:"scope_overlap,omitempty" jsonschema:"present when at least one campaign item is in flight (running or paused with a run): per in-flight item, the OTHER in-flight items' runs (or their decomposition slices) whose effective scope shares exact paths with it — merge one while the other is mid-implement and the other can strand. Advisory only. truncated marks items beyond the read cap; read_failures names items whose overlap read failed (a token without read:audit fails every read). To sequence a NEW item behind overlapping work, make it depend on the LAST still-open overlapping item in queue order (not the first), and plan it once that item's PR has opened: an unstarted item has no plan scope to overlap yet, so this block cannot show it"`
	// DependencyRefresh passes the backend's monotone dependency refresh block
	// through (E86.47 / #4358).
	DependencyRefresh *campaignDependencyRefresh `json:"dependency_refresh,omitempty" jsonschema:"the monotone dependency refresh this poll ran: tracker blocked-by links and Depends-on lines re-read for unstarted items; edges are only ever ADDED (held), never removed, and an edge an operator dropped with fishhawk_drop_campaign_dependencies is never re-added. skipped_reason is in_flight/min_interval (30 s per campaign)/foreign_account/repo_not_visible/no_candidates/insufficient_scope (the caller lacks write:campaigns, is run-bound or anonymous: the persisted DAG is served, no tracker read); warnings name an unrecorded or unreadable refresh. Absent when the deployment disables it"`
	// DispatchHold passes the backend's active hotfix dispatch hold through
	// (E83.100 / #4234).
	DispatchHold *campaignDispatchHold `json:"dispatch_hold,omitempty" jsonschema:"present while a fishhawk_campaign_hotfix hold_dispatch hold is active: new implement dispatches of the campaign's other (non-expedited) items are refused campaign_dispatch_held until the hotfix item or its run is terminal or expires_at passes. Absent when not held"`

	// PendingAmendments passes the backend's campaign-wide pending
	// scope-amendment block through (E86.85 / #4486).
	PendingAmendments *campaignPendingAmendments `json:"pending_amendments,omitempty" jsonschema:"every PENDING scope amendment on any run of the campaign (each item's linked run, whatever the item state, plus its recovery and decomposition descendants), oldest requested_at first; decision_live is true while the filing stage has not settled (an agent may still be waiting), false for a still-pending request on a settled stage. Decide one with fishhawk_decide_scope_amendment on amendment.run_id. ABSENT when the backend did not compute it — an older backend, a read failure, or a caller without read:audit — which is NOT the same claim as a present block with items [] (computed, none pending). truncated marks a run set past the backend's cap (#4486)"`

	// AutoStartRefusal passes the backend's campaign-driver auto-start refusal
	// through (E88.1 / #4525).
	AutoStartRefusal *campaignAutoStartRefusal `json:"auto_start_refusal,omitempty" jsonschema:"present while the server-side campaign driver runs and cannot auto-start this RUNNING campaign, so it starts none of its items: reason is working_dir_unbound (the resolved runner_kind is local and the campaign binds no working_dir), working_dir_not_absolute (the bound working_dir is relative) or campaign_runner_kind_invalid (the recorded runner_kind is not a valid kind); runner_kind and runner_kind_source (campaign: the campaign's recorded runner_kind; auto_start_flag: the deployment's --auto-start-runner-kind) name the resolution; remedy names the operator-driven path (fishhawk_start_campaign_item_run with an absolute working_dir). Absent when the driver is off, the campaign is not running, or it auto-starts normally"`

	// AllStop / AllStopUnavailable pass the backend's repository all stop
	// block through (ADR-151 D5, E116.1 / #5710).
	AllStop            *RunAllStop `json:"all_stop,omitempty" jsonschema:"the repository all stops binding the campaign's repository for the campaign's account (ADR-151 D5): nothing new is admitted for its runs (host dispatch, merge, specialist jobs, an operator review re-run) until every binding stop is released; in-flight stages continue. reason and owner_subject are withheld from a run-bound or anonymous caller and for a stop in another tenanted partition. Read or release a stop with fishhawk_all_stop. Absent when no stop binds or the campaign is terminal"`
	AllStopUnavailable bool        `json:"all_stop_unavailable,omitempty" jsonschema:"true when the backend could not read the repository all stop for this campaign; every admission point fails closed on it"`
}

// appendCampaignItemsInput is the fishhawk_append_campaign_items tool's input.
type appendCampaignItemsInput struct {
	CampaignID            string   `json:"campaign_id" jsonschema:"the campaign UUID to append to (pending, running, paused or awaiting_human)"`
	Items                 []string `json:"items" jsonschema:"1..50 issue refs to append (N, #N or issue:N); each is resolved on the tracker with its blocked-by links and Depends-on lines"`
	AllowExternalBlockers bool     `json:"allow_external_blockers,omitempty" jsonschema:"admit a NEW item's dependency on an issue that is not a campaign member: the edge is persisted and HOLDS the item blocked until released. Without it such an edge refuses the append"`
}

// appendCampaignItemsOutput carries the campaign and the appended items.
type appendCampaignItemsOutput struct {
	Campaign              Campaign                      `json:"campaign"`
	Appended              []appendedCampaignItem        `json:"appended"`
	SatisfiedDependencies []satisfiedCampaignDependency `json:"satisfied_dependencies,omitempty"`
}

// campaignHotfixInput is the fishhawk_campaign_hotfix tool's input.
type campaignHotfixInput struct {
	CampaignID   string `json:"campaign_id" jsonschema:"the non-terminal campaign UUID to add the hotfix to (pending, running, paused or awaiting_human)"`
	Issue        string `json:"issue" jsonschema:"the ONE urgent issue to add (N, #N or issue:N); it must not already be a campaign member"`
	Workflow     string `json:"workflow,omitempty" jsonschema:"the workflow the item runs under; default hotfix_change. A workflow id matching ^[a-z][a-z0-9_]*$, at most 100 bytes. It must be declared by the repository spec on its default branch (workflow_not_registered otherwise, never a silent fallback)"`
	Reason       string `json:"reason,omitempty" jsonschema:"why this is a hotfix, at most 1000 bytes; REQUIRED for any workflow other than hotfix_change. Recorded on the audit chain and shown as the item's expedite_reason"`
	HoldDispatch bool   `json:"hold_dispatch,omitempty" jsonschema:"also hold the campaign: new implement dispatches of its other (non-expedited) items are refused until the hotfix item or its run is terminal, or 2 h pass. Running stages continue. One hold per campaign"`
}

// campaignHotfixOutput carries the campaign, the expedited item and the hold.
type campaignHotfixOutput struct {
	Campaign     Campaign              `json:"campaign"`
	Item         campaignHotfixItem    `json:"item" jsonschema:"the expedited item: expedited, expedite_kind, workflow and expedite_reason set; position is the queue head (min(existing)-1, possibly negative)"`
	DispatchHold *campaignDispatchHold `json:"dispatch_hold,omitempty" jsonschema:"the hold placed by hold_dispatch; absent without it"`
	NextStep     string                `json:"next_step" jsonschema:"how to start the expedited item"`
}

// campaignScopeOverlapMaxItemReads bounds the per-poll scope-overlap reads
// (one GET /v0/runs/{run_id}/scope-overlap per in-flight item), so a drive
// tick on a wide campaign cannot fan out unboundedly. Items beyond it are
// reported via truncated, never capped silently.
const campaignScopeOverlapMaxItemReads = 8

// campaignScopeOverlap is the campaign-status scope_overlap block (#4118).
// UNEXPORTED, like gateViewFanInConflict, so the export baseline is unchanged.
type campaignScopeOverlap struct {
	Items        []campaignItemScopeOverlap `json:"items" jsonschema:"one entry per in-flight item whose overlap read succeeded; always an array"`
	Truncated    bool                       `json:"truncated,omitempty" jsonschema:"true when more in-flight items existed than the per-poll read cap; the extra items were not read"`
	ReadFailures []string                   `json:"read_failures,omitempty" jsonschema:"issue refs of in-flight items whose overlap read failed"`
}

// campaignItemScopeOverlap is one in-flight item's overlap with the OTHER
// in-flight items, filtered from its live scope-overlap read.
type campaignItemScopeOverlap struct {
	IssueRef          string            `json:"issue_ref" jsonschema:"the campaign item"`
	RunID             string            `json:"run_id" jsonschema:"the item's run"`
	SelfScopeResolved bool              `json:"self_scope_resolved" jsonschema:"false when the item's run has no resolvable scope yet (no plan), so an empty overlaps[] says nothing"`
	Overlaps          []scopeOverlapRun `json:"overlaps" jsonschema:"overlapping runs that are another in-flight item's run, or a decomposition slice of one (decomposed_from); always an array"`
}

// campaignScopeOverlapItemInFlight reports whether a campaign item counts as
// in flight for the overlap block: running or paused (a paused item's run is
// parked at a gate, still holding its files).
func campaignScopeOverlapItemInFlight(state string) bool {
	return state == "running" || state == "paused"
}

// campaignScopeOverlapFor composes the campaign-status scope_overlap block
// (#4118), modelled on acceptanceSlotFor: in-flight items (running or paused
// with a parseable run_id), at most campaignScopeOverlapMaxItemReads reads.
// Each item's live overlap is filtered to entries whose run_id is ANOTHER
// in-flight item's run, or whose decomposed_from is one (a decomposed item's
// slice children). A per-item read failure lists the item in read_failures and
// never fails the status snapshot. Nil when no item is in flight.
func (r *runResolver) campaignScopeOverlapFor(ctx context.Context, items []CampaignItem) *campaignScopeOverlap {
	type candidate struct {
		item  CampaignItem
		runID uuid.UUID
	}
	var inFlight []candidate
	itemRuns := map[string]bool{}
	for _, it := range items {
		if !campaignScopeOverlapItemInFlight(it.State) {
			continue
		}
		parsed, perr := uuid.Parse(strings.TrimSpace(it.RunID))
		if perr != nil {
			continue
		}
		inFlight = append(inFlight, candidate{item: it, runID: parsed})
		itemRuns[parsed.String()] = true
	}
	if len(inFlight) == 0 {
		return nil
	}
	out := &campaignScopeOverlap{Items: []campaignItemScopeOverlap{}}
	if len(inFlight) > campaignScopeOverlapMaxItemReads {
		out.Truncated = true
		inFlight = inFlight[:campaignScopeOverlapMaxItemReads]
	}
	for _, c := range inFlight {
		ov, err := r.api.GetScopeOverlap(ctx, c.runID)
		if err != nil {
			out.ReadFailures = append(out.ReadFailures, c.item.IssueRef)
			continue
		}
		self := c.runID.String()
		entry := campaignItemScopeOverlap{
			IssueRef:          c.item.IssueRef,
			RunID:             self,
			SelfScopeResolved: ov.SelfScopeResolved,
			Overlaps:          []scopeOverlapRun{},
		}
		for _, o := range ov.Overlaps {
			otherItem := o.RunID != self && itemRuns[o.RunID]
			sliceOfOtherItem := o.DecomposedFrom != "" && o.DecomposedFrom != self && itemRuns[o.DecomposedFrom]
			if otherItem || sliceOfOtherItem {
				entry.Overlaps = append(entry.Overlaps, o)
			}
		}
		out.Items = append(out.Items, entry)
	}
	return out
}

// ResumeCampaignInput is the fishhawk_resume_campaign tool's input.
type ResumeCampaignInput struct {
	CampaignID string `json:"campaign_id" jsonschema:"the paused campaign's UUID to hand back to the auto-driver"`
}

// ResumeCampaignOutput carries the updated (resumed) campaign row.
type ResumeCampaignOutput struct {
	Campaign Campaign `json:"campaign"`
}

// CancelCampaignInput is the fishhawk_cancel_campaign tool's input.
type CancelCampaignInput struct {
	CampaignID string `json:"campaign_id" jsonschema:"the campaign UUID to cancel (marks it and its unfinished items cancelled)"`
}

// CancelCampaignOutput carries the updated (cancelled) campaign row.
type CancelCampaignOutput struct {
	Campaign Campaign `json:"campaign"`
}

// registerStartCampaign wires the fishhawk_start_campaign tool (E25.8 / #1447).
//
// Auth: a write tool — operator-side fhk_* tokens with scope write:campaigns
// (the backend handler calls requireWriteScope("write:campaigns")). A
// runner-bound fhm_* token surfaces a 403 as a tool error.
func registerStartCampaign(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_start_campaign",
		Description: strings.TrimSpace(`
Start a campaign from an epic. Use this when you want the operator-agent to
drive a whole epic's child issues as a dependency-ordered campaign rather than
starting each run by hand — the campaign counterpart to fishhawk_start_run
(which opens a single run). It queries the epic's children + depends_on edges,
wave-orders them into a DAG, and persists the campaign; poll it afterwards with
fishhawk_get_campaign_status and hand a paused campaign back with
fishhawk_resume_campaign. On a deployment that runs the campaign driver the
campaign opens running at create, and the driver starts its eligible items on
its next tick, so there is no first item to start by hand; elsewhere it stays
pending until the first fishhawk_start_campaign_item_run.

Preview first (#5214): call fishhawk_preview_campaign with the same source and
read its edges[].source and warnings[] before starting. Sequencing stated only
in prose (anything that is not a native "blocked by" link or a line-start
'Depends on:' body line) produces NO edge, so that item lands in wave 0 and can
start alongside the work it was meant to follow; add a real edge and preview
again. Pre-flight: start from a clean, current checkout of the base branch, and
re-run the preview after any tracker edit, because the DAG is assembled from
the tracker as it reads at this call (a later status poll only ever ADDS
edges). checkout_warnings on the result reports a dirty or off-base
working_dir; an uncommitted .fishhawk/ edit is invisible to the campaign's runs
until it is committed and pushed, because they fetch the spec from the forge.

repo (owner/name) is required, plus ONE of epic_ref / items. pause_policy is
optional — pause_campaign (the default, block the whole campaign at a gate
hand-off) or pause_item (continue the other items). Two ways to scope the batch:
pass epic_ref to decompose an epic's children, optionally narrowed by items (a
subset of the epic's child issue refs — every item must be a child of the epic,
the DAG is built over just those items); OR omit epic_ref and pass items alone to
assemble a NO-EPIC campaign over exactly that issue list (#2051), resolving each
issue's depends_on directly with no shared epic parent. In both modes an included
item whose depends_on points at an issue outside the set fails
campaign_dangling_dependency (that dependency must run within the batch); with
epic_ref, a non-child item fails campaign_item_not_child. operator_agent is optional — a
campaign-level operator_agent delegation block that REPLACES (wins wholesale
over) every issue-run's per-workflow operator_agent contract for the whole
campaign; an explicit empty {} is a valid wholesale override with no delegated
knobs (page on every action); omit to leave each issue-run on its workflow
default. working_dir is optional but bind it here for a LOCAL campaign: it is the
absolute path to the checkout this campaign's item runs execute in (you resolve
your own checkout, you are running inside one), bound ONCE so every item run
inherits it — pass it here instead of repeating an identical path on every
fishhawk_start_campaign_item_run call. A non-absolute working_dir is refused
before any backend call; a local item run whose campaign carries no binding and
that passes none is refused working_dir_required. runner_kind is optional too:
'local', 'github_actions' or 'gitlab_ci', recorded on the campaign and inherited
by every item run — bind runner_kind 'local' here together with working_dir for
a local campaign. Omitted, item runs take 'local' when the campaign binds
working_dir, else github_actions; an invalid value is refused
validation_failed. A write tool:
needs an operator token with write:campaigns scope (a runner-bound token is
rejected 403). An epic whose dependency edges point outside its own children
fails campaign_dangling_dependency; a requested item that is not a child of the
epic fails campaign_item_not_child; a repo without the GitHub App installed
fails repo_not_installed; a malformed or unknown-field operator_agent fails
validation_failed.

provider is optional — the work-item provider id ('github_projects', 'gitlab' or
'jira') this campaign is assembled against, defaulting to the repo's
work-management conventions. Reach for it when a 501 provider_unimplemented says
the conventions-resolved provider is not one this deployment registered: the
refusal names the registered set and a remedy, and passing one of those ids here
corrects the call in-band with no daemon restart. An unregistered id is refused
400 validation_failed before any forge round-trip. The GitLab work-item provider
serves both campaign sources (epic_ref and items) since #3658; only a GitLab
Premium group-epic ref is refused (campaign_epic_ref_group_unsupported).

Dependency sources (#4028). depends_on edges come from the tracker's native
"blocked by" relation (source native) and from every line-start 'Depends on:'
body line (source legacy_text); an edge present in both counts once, as native.
satisfied_dependencies entries carry that source. warnings names each item
relying on a legacy_text edge, with its targets and the remedy (add a native
"blocked by" link): it is informational and never refuses the start. A native
read that fails refuses the start with 502 native_dependency_read_failed,
naming the issue (details issue_ref) and the reason (truncated, forbidden,
not_found, unsupported or read_failed) rather than assembling without the edge.
`),
	}, resolver.startCampaign)
}

// registerPreviewCampaign wires the fishhawk_preview_campaign tool (#3647).
//
// Auth: the SAME write:campaigns scope fishhawk_start_campaign needs. A preview
// costs the identical per-item forge sweep and is the pre-flight of a write, so
// it is not widened to read-only tokens.
func registerPreviewCampaign(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_preview_campaign",
		Description: strings.TrimSpace(`
Preview what fishhawk_start_campaign WOULD assemble, without creating anything.
It CREATES NOTHING: no campaign, no items, no audit entry — it resolves the same
item set, runs the same assembly, and returns the wave-ordered DAG or the
depends_on edges that block it.

Use this as the pre-flight for fishhawk_start_campaign's dependency-closure
constraint. A campaign must be dependency-CLOSED: every depends_on target of an
included item must itself be in the batch, and fishhawk_start_campaign refuses a
set that is not with campaign_dangling_dependency. Assembling a closed set by
hand means guessing and re-reading a refusal. This verb turns that into a loop:
preview, read closure_candidates, add those refs to items, preview again, and
start the campaign once valid is true.

repo (owner/name) is required, plus ONE of epic_ref / items / grooming_run_id —
the same three sources fishhawk_start_campaign takes, refused in the same
combinations. provider is optional and selects the work-item provider the DAG is
resolved against: pass the SAME value you will pass to fishhawk_start_campaign,
since a preview resolved against a different provider is not a preview of that
start.

Reading the report. valid:true means fishhawk_start_campaign with this same
source would create the campaign; waves is the dispatch order and items carries
each issue's wave, depends_on and queue position. valid:false means it would be
refused: dangling names every blocking edge with its from/to/reason/remedy, and
items STILL carries the resolved items and their in-set edges so you can see the
partial graph. closure_candidates names the issues to ADD to items to close the
set — and it is deliberately NOT every dangling target: a target_closed_incomplete
target (closed without completing) or a target_state_unreadable one cannot be
satisfied by widening, so it is reported in dangling but never offered as a
candidate. closure_candidates is ONE HOP: adding those refs can surface a new
generation of dangling edges, so iterate until valid rather than reading one
preview as a completeness proof. human_led lists the items whose autonomy tier
is low: while they stay low the campaign never agent-starts them
(fishhawk_start_campaign_item_run refuses each with item_human_led), so plan for
a human to lead them out of band.

Advisory hazards (#5221). Three blocks report hazards before the campaign
exists. None of them changes valid, waves or items, and each appears only when
it found something, on the valid, dangling and cycle reports alike.
- human_led entries carry issue_ref, position (the zero-based queue position),
  blocked_dependents (the in-set items that wait behind it, transitively) and a
  remedy. Independent items still run. To start without the item, preview an
  items list without it AND its blocked_dependents. On a grooming_run_id preview,
  grooming_order_limit=N excludes an item at position N > 0; an item at position
  0 heads the order and no limit can exclude it (0 means no cap).
- preview.admission_screen is the same ADVISORY screen fishhawk_start_campaign
  runs: items labelled runnable:no (no agent run is expected) and items whose
  title or body names a path the implement-stage forbidden_paths forbid (an
  implement agent cannot edit it). The forbidden-path class screens the one
  workflow named by admission_screen.workflow_id: the campaign driver's
  workflow, feature_change by default. It covers only the driver workflow, not
  a workflow chosen later per item. forbidden_paths_screened:false means the
  forbidden-path class could not run, including when the spec does not define
  that workflow. The preview writes no audit row. Drop or re-scope a flagged
  item, or plan to lead it by hand.
- preview.path_overlap lists pairs of items whose title or body name the same
  file path while no depends_on chain orders them. class code means their plans
  may conflict: add a native blocked-by link so the later item plans after the
  earlier one's PR opens, or confirm they touch unrelated parts of the file.
  class docs_only means only documentation paths are shared and parallel plans
  are fine. It is lexical over issue prose, so read the paths before acting;
  pairs are ranked rarest path first and capped, with total_pairs the uncapped
  count. Re-preview after any tracker edit.

A dangling set and a cycle are REPORTS at 200, not errors. Request-shaped
problems are still refusals, identical to fishhawk_start_campaign's: a malformed
items ref fails campaign_item_ref_invalid, a non-child subset ref fails
campaign_item_not_child, a repo without the GitHub App fails repo_not_installed,
and a provider that cannot resolve an arbitrary issue set fails
issue_set_resolution_unsupported. A write tool: needs an operator token with
write:campaigns scope.

Dependency sources (#4028). edges lists every in-set depends_on edge with its
source: native (the tracker's "blocked by" relation) or legacy_text (a
line-start 'Depends on:' body line; every such line is read). dangling and
satisfied_dependencies entries carry the same source. warnings names each item
relying on a legacy_text edge and the remedy (add a native "blocked by" link);
it is informational and never makes the set invalid. A native read that fails
is a refusal, 502 native_dependency_read_failed naming the issue (details
issue_ref) and the reason, never a report built without the edge.
`),
	}, resolver.previewCampaign)
}

// previewCampaign is the tool handler. Its client-side source validation mirrors
// startCampaign's so a conflicting request costs no backend round-trip; the
// backend enforces the same rules independently.
func (r *runResolver) previewCampaign(ctx context.Context, _ *mcp.CallToolRequest, in PreviewCampaignInput) (*mcp.CallToolResult, PreviewCampaignOutput, error) {
	repo := strings.TrimSpace(in.Repo)
	if repo == "" {
		return nil, PreviewCampaignOutput{}, errors.New("repo is required (owner/name)")
	}
	groomingRunID := strings.TrimSpace(in.GroomingRunID)
	if strings.TrimSpace(in.EpicRef) == "" && len(in.Items) == 0 && groomingRunID == "" {
		return nil, PreviewCampaignOutput{}, errors.New("one of epic_ref, items or grooming_run_id is required: pass epic_ref to preview an epic's children, items alone to preview an explicit issue list, or grooming_run_id to preview an approved grooming run's ratified order")
	}
	if groomingRunID != "" {
		if strings.TrimSpace(in.EpicRef) != "" {
			return nil, PreviewCampaignOutput{}, errors.New("grooming_run_id cannot be combined with epic_ref: the approved grooming order IS the item set — pass grooming_run_id alone, or drop it and preview the epic")
		}
		if len(in.Items) > 0 {
			return nil, PreviewCampaignOutput{}, errors.New("grooming_run_id cannot be combined with items: the approved grooming order IS the item set — pass grooming_run_id alone, or drop it and name the items explicitly")
		}
		if in.GroomingLimit < 0 {
			return nil, PreviewCampaignOutput{}, fmt.Errorf("grooming_order_limit %d must be >= 0 (0 means no cap)", in.GroomingLimit)
		}
	}

	var groomingSource *campaignGroomingSource
	if groomingRunID != "" {
		groomingSource = &campaignGroomingSource{
			RunID:           groomingRunID,
			Limit:           in.GroomingLimit,
			AllowSuperseded: in.GroomingAllowSuperseded,
		}
	}

	preview, err := r.api.PreviewCampaign(ctx, campaignPreviewRequest{
		Repo:    repo,
		EpicRef: in.EpicRef,
		Items:   in.Items,
		// Forwarded verbatim — the backend is the registry authority, so the
		// client does not second-guess the id. Empty omits the key entirely.
		Provider:       strings.TrimSpace(in.Provider),
		GroomingSource: groomingSource,
	})
	if err != nil {
		// Map the backend's REQUEST-shaped refusals onto operator-actionable
		// tool errors. Note what is deliberately ABSENT: there is no
		// campaign_dangling_dependency case, because at this endpoint a dangling
		// set is a 200 REPORT the caller reads, not an error.
		var ae *apiError
		if errors.As(err, &ae) {
			switch ae.Code {
			case "repo_not_installed":
				return nil, PreviewCampaignOutput{}, fmt.Errorf(
					"repo_not_installed: %s — install the Fishhawk GitHub App on %s before previewing a campaign", ae.Message, repo)
			case "campaign_item_ref_invalid":
				return nil, PreviewCampaignOutput{}, fmt.Errorf(
					"campaign_item_ref_invalid: %s — an items ref is not a valid issue reference; pass a bare number (101), #101, or issue:101 for every items entry", ae.Message)
			case "campaign_item_not_child":
				return nil, PreviewCampaignOutput{}, fmt.Errorf(
					"campaign_item_not_child: %s — an items ref is not a child of epic %s; pass only issue refs that are children of the epic, or omit items to preview every child", ae.Message, in.EpicRef)
			case "issue_set_resolution_unsupported":
				return nil, PreviewCampaignOutput{}, fmt.Errorf(
					"issue_set_resolution_unsupported: %s — the repo's work-item provider cannot resolve an arbitrary issue set without an epic; pass epic_ref instead", ae.Message)
			case "issue_set_resolution_timeout":
				return nil, PreviewCampaignOutput{}, fmt.Errorf(
					"issue_set_resolution_timeout: %s — resolving %v of %v items exceeded the server's %v-second budget. Preview a smaller set (or pass grooming_order_limit %v)",
					ae.Message, ae.Details["resolved"], ae.Details["items_total"], ae.Details["budget_seconds"], ae.Details["suggested_grooming_order_limit"])
			case "campaign_repo_unconfigured":
				return nil, PreviewCampaignOutput{}, fmt.Errorf(
					"campaign_repo_unconfigured: %s — this deployment has no campaign repository wired, so there is no campaign to preview", ae.Message)
			case "validation_failed":
				// The ONE validation_failed shape carrying an operator-actionable
				// remedy the generic wrapper cannot: an UNREGISTERED `provider`
				// (#3645). Mirrors startCampaign's arm so the two verbs answer the
				// same refusal in the same words. Every OTHER validation_failed
				// falls out of the switch to the generic wrapper below.
				if field, _ := ae.Details["field"].(string); field == "provider" {
					return nil, PreviewCampaignOutput{}, fmt.Errorf(
						"validation_failed: %s — provider %v is not registered on this deployment; pass one of %v, or omit provider to take the repo's work-management conventions",
						ae.Message, ae.Details["got"], ae.Details["registered"])
				}
			case "provider_unimplemented":
				// The backend's static-literal `remedy` VERBATIM, for the reason
				// startCampaign's arm gives: it is mode-dependent, so re-deriving
				// it here would flatten two modes into one wrong message.
				return nil, PreviewCampaignOutput{}, fmt.Errorf(
					"provider_unimplemented: %s — the resolved work-item provider is %v and this deployment has registered %v; %v",
					ae.Message, ae.Details["provider"], ae.Details["registered"], ae.Details["remedy"])
			}
		}
		return nil, PreviewCampaignOutput{}, err
	}
	return nil, PreviewCampaignOutput{Preview: *preview, HumanLed: previewHumanLed(preview.Items, groomingRunID != "")}, nil
}

// startCampaign is the tool handler.
func (r *runResolver) startCampaign(ctx context.Context, _ *mcp.CallToolRequest, in StartCampaignInput) (*mcp.CallToolResult, StartCampaignOutput, error) {
	repo := strings.TrimSpace(in.Repo)
	if repo == "" {
		return nil, StartCampaignOutput{}, errors.New("repo is required (owner/name)")
	}
	// epic_ref is OPTIONAL as of #2051; require epic_ref OR a non-empty items
	// list (pass epic_ref to decompose an epic, or items alone for the no-epic
	// variant). The server owns the branch decision — the client forwards both.
	groomingRunID := strings.TrimSpace(in.GroomingRunID)
	if strings.TrimSpace(in.EpicRef) == "" && len(in.Items) == 0 && groomingRunID == "" {
		return nil, StartCampaignOutput{}, errors.New("one of epic_ref, items or grooming_run_id is required: pass epic_ref to decompose an epic, items alone to assemble a no-epic campaign over an explicit issue list, or grooming_run_id to build the queue from an approved grooming run's ratified order")
	}
	// The three sources are MUTUALLY EXCLUSIVE, refused CLIENT-SIDE before any
	// backend call so the conflict costs no round-trip. Refusal, not precedence:
	// a silent winner among three sources is how an operator gets a batch they
	// did not ask for. The backend enforces the same rule independently.
	if groomingRunID != "" {
		if strings.TrimSpace(in.EpicRef) != "" {
			return nil, StartCampaignOutput{}, errors.New("grooming_run_id cannot be combined with epic_ref: the approved grooming order IS the item set — pass grooming_run_id alone, or drop it and decompose the epic")
		}
		if len(in.Items) > 0 {
			return nil, StartCampaignOutput{}, errors.New("grooming_run_id cannot be combined with items: the approved grooming order IS the item set — pass grooming_run_id alone, or drop it and name the items explicitly")
		}
		if in.GroomingLimit < 0 {
			return nil, StartCampaignOutput{}, fmt.Errorf("grooming_order_limit %d must be >= 0 (0 means no cap)", in.GroomingLimit)
		}
	}

	// working_dir guard (E48.87 / #2527), fired BEFORE the r.api round-trip so a
	// refusal dials no backend and creates no campaign. Purely SYNTACTIC — it
	// needs no I/O — and transport-independent, mirroring the per-item guard
	// #2498 put on start_campaign_item_run. A relative binding would resolve
	// against the fishhawkd host's cwd and, because a campaign binding is
	// inherited, would poison every item run in the batch.
	workingDir := strings.TrimSpace(in.WorkingDir)
	if workingDir != "" {
		if !filepath.IsAbs(workingDir) {
			return nil, StartCampaignOutput{}, fmt.Errorf(
				"working_dir %q must be an absolute path: a relative path resolves against the fishhawkd host's cwd, not your project; resolve your own checkout and pass its absolute path — it binds the campaign and every item run inherits it", workingDir)
		}
		// Confinement (E66.63 / #3589), still before any dial: a campaign
		// binding is INHERITED by every item run in the batch, so an
		// out-of-root binding accepted here would poison all of them.
		if err := r.confinePath("working_dir", workingDir); err != nil {
			return nil, StartCampaignOutput{}, err
		}
		workingDir = filepath.Clean(workingDir)
	}

	// Marshal the OPTIONAL campaign-level operator_agent override back to opaque
	// JSON for the request body. Presence (non-nil map) is the discriminator:
	// encoding/json leaves an omitted field as a nil map but unmarshals an
	// explicit {} into a non-nil empty map, so != nil correctly distinguishes the
	// two. An omitted override (nil) stays nil so CreateCampaign omits the field
	// and the campaign inherits each issue-run's workflow contract. A present
	// override — even the empty map {} (wholesale override: no delegated knobs,
	// page on every action) — is marshaled and carried verbatim to the REST
	// layer; an empty map marshals to the two-byte "{}", which the request
	// body's json.RawMessage omitempty field preserves (omitempty drops only nil
	// and zero-length byte slices, not a populated "{}"). The backend is the
	// validation authority; we only carry the bytes.
	var operatorAgent json.RawMessage
	if in.OperatorAgent != nil {
		b, err := json.Marshal(in.OperatorAgent)
		if err != nil {
			return nil, StartCampaignOutput{}, fmt.Errorf("operator_agent is not encodable as JSON: %w", err)
		}
		operatorAgent = b
	}

	// The grooming source is a typed block, not three loose parameters, so it
	// cannot be transposed with the string arguments above.
	var groomingSource *campaignGroomingSource
	if groomingRunID != "" {
		groomingSource = &campaignGroomingSource{
			RunID:           groomingRunID,
			Limit:           in.GroomingLimit,
			AllowSuperseded: in.GroomingAllowSuperseded,
		}
	}

	created, err := r.api.CreateCampaign(ctx, campaignCreateRequest{
		Repo:          repo,
		EpicRef:       in.EpicRef,
		PausePolicy:   in.PausePolicy,
		OperatorAgent: operatorAgent,
		Items:         in.Items,
		WorkingDir:    workingDir,
		// The OPTIONAL campaign-level runner kind (#4485), forwarded trimmed and
		// NEVER defaulted here: the backend validates it, and an omitted value is
		// what lets the item-run ladder fall back on the working_dir binding.
		RunnerKind:     strings.TrimSpace(in.RunnerKind),
		GroomingSource: groomingSource,
		// The OPTIONAL work-item provider selector (#3645). Forwarded verbatim
		// — the backend is the registry authority, so the client does not
		// second-guess the id. Empty omits the key entirely.
		Provider: strings.TrimSpace(in.Provider),
	})
	if err != nil {
		// Map the backend's gate codes onto operator-actionable tool errors.
		var ae *apiError
		if errors.As(err, &ae) {
			switch ae.Code {
			case "repo_not_installed":
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"repo_not_installed: %s — install the Fishhawk GitHub App on %s before starting a campaign", ae.Message, repo)
			case "campaign_item_ref_invalid":
				// One message for BOTH assembly paths (#2176): it must not assume
				// an epic_ref is present, since the no-epic variant has none. The
				// backend message names the offending ref.
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"campaign_item_ref_invalid: %s — an items ref is not a valid issue reference; pass a bare number (101), #101, or issue:101 for every items entry", ae.Message)
			case "campaign_epic_ref_group_unsupported":
				// #3648: a GitLab group-epic ref. The remedy is CAPABILITY-AWARE
				// (operator condition 1): recommend items mode ONLY when the
				// resolved provider serves it, else point at standalone runs — the
				// backend passes campaign_sources_supported for exactly this.
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"campaign_epic_ref_group_unsupported: %s — %s", ae.Message, groupEpicRemedy(ae.Details))
			case "campaign_epic_ref_invalid":
				// #3648: an epic_ref that is cross-repo or unrecognized. The epic is
				// resolved in the campaign's OWN repo, so name the three accepted
				// same-repo forms.
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"campaign_epic_ref_invalid: %s — pass an epic issue in the campaign's repo as a bare number (25), #25, or issue:25", ae.Message)
			case "epic_children_unsupported":
				// #3648: the resolved provider cannot decompose an epic. Name ONLY
				// the sources it actually serves (from campaign_sources_supported),
				// falling back to standalone runs when it serves none (the GitLab
				// case) or the detail is absent (an older backend).
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"epic_children_unsupported: %s — %s", ae.Message, campaignSourcesRemedy(ae.Details))
			case "issue_set_resolution_unsupported":
				// #3648: the resolved provider cannot resolve a no-epic issue set.
				// Same capability-aware remedy as epic_children_unsupported.
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"issue_set_resolution_unsupported: %s — %s", ae.Message, campaignSourcesRemedy(ae.Details))
			case "campaign_item_not_child":
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"campaign_item_not_child: %s — an items ref is not a child of epic %s; pass only issue refs that are children of the epic, or omit items to sweep every child", ae.Message, in.EpicRef)
			case "campaign_dangling_dependency":
				// Branch the operator remedy on which categories the backend
				// enriched into details (#2120, #2953). Render EVERY present
				// category (multi-cause composition), so a mixed refusal names each
				// applicable remedy. Four causes: an out-of-epic/out-of-batch OPEN
				// target ("not a fellow child" / WIDEN); an excluded-but-incomplete
				// subset sibling (include-in-items / omit-items); a closed-but-not-
				// completed target (reopen/replace/drop — no widen, #2953); an
				// unreadable target (retry, #2953). Fall back to the not_child
				// wording when details are absent (older backend).
				_, notChild := ae.Details["dangling_not_child"]
				_, excluded := ae.Details["dangling_excluded_incomplete"]
				_, closedIncomplete := ae.Details["dangling_closed_incomplete"]
				_, unreadable := ae.Details["dangling_state_unreadable"]
				const notChildRemedy = "an epic child declares a depends_on that is not a fellow child of %s; fix the epic's dependency edges and retry"
				const excludedRemedy = "an included item's depends_on targets a sibling excluded from items that is not yet complete; include it in items, or omit items to sweep every child so a completed dependency auto-settles"
				// #2953: a closed-but-not-completed target has NO widen-the-batch
				// remedy. Deliberately avoids the literal "grooming_order_limit" so a
				// closed-only refusal message can assert its absence — the operator
				// condition-1/7 requirement that a done-but-not_planned dependency is
				// NOT offered a limit change it can never satisfy.
				const closedIncompleteRemedy = "a depends_on targets an issue closed WITHOUT completing (not_planned/duplicate); its work did not land, so widening the batch cannot include it — reopen or replace the dependency, or drop the edge"
				// unreadableRemedyClause (defined below) names the unreadable edges and
				// only appends the cross-repo `unparsable:` explanation when at least
				// one rendered edge actually carries that prefix (#2956, operator
				// condition 5) — a transient forge-read failure on a numeric target
				// renders `issue:N` and must not be labelled a cross-repo cause.
				unreadableEdges, _ := ae.Details["dangling_state_unreadable"].([]any)

				// A grooming-order / no-epic batch has its OWN not_child remedy: the
				// operator cannot "fix the epic's edges" for a batch that has no epic
				// — an OPEN out-of-batch target is fixed by WIDENING the batch (raise
				// or drop grooming_order_limit) or dropping the edge (#2238 AC7). The
				// widen clause renders ONLY when dangling_not_child is present (the one
				// case widening reaches); the closed/unreadable clauses are shared.
				if src, _ := ae.Details["dangling_source"].(string); src == "grooming_order" {
					var clauses []string
					if notChild {
						edges, _ := ae.Details["dangling_not_child"].([]any)
						clauses = append(clauses, fmt.Sprintf("contains an item whose depends_on targets an issue OUTSIDE the batch%s; either WIDEN the batch so the dependency is included (raise or drop grooming_order_limit, which is currently %v), or DROP the edge on the depending issue", formatDanglingEdges(edges), ae.Details["grooming_order_limit"]))
					}
					if closedIncomplete {
						clauses = append(clauses, closedIncompleteRemedy)
					}
					if unreadable {
						clauses = append(clauses, unreadableRemedyClause(unreadableEdges))
					}
					if len(clauses) == 0 {
						// Older backend sent no categories under the grooming source:
						// keep the widen fallback so the operator still has a remedy.
						clauses = append(clauses, fmt.Sprintf("contains an item whose depends_on targets an issue OUTSIDE the batch; either WIDEN the batch (raise or drop grooming_order_limit, which is currently %v), or DROP the edge on the depending issue", ae.Details["grooming_order_limit"]))
					}
					return nil, StartCampaignOutput{}, fmt.Errorf(
						"campaign_dangling_dependency: %s — the grooming order's batch (from run %v) %s",
						ae.Message, ae.Details["grooming_run_id"], strings.Join(clauses, "; "))
				}

				var clauses []string
				if notChild {
					clauses = append(clauses, fmt.Sprintf(notChildRemedy, in.EpicRef))
				}
				if excluded {
					clauses = append(clauses, excludedRemedy)
				}
				if closedIncomplete {
					clauses = append(clauses, closedIncompleteRemedy)
				}
				if unreadable {
					clauses = append(clauses, unreadableRemedyClause(unreadableEdges))
				}
				if len(clauses) == 0 {
					// Older backend / no categories: keep the pre-#2120 not_child
					// wording so the message still names a remedy.
					clauses = append(clauses, fmt.Sprintf(notChildRemedy, in.EpicRef))
				}
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"campaign_dangling_dependency: %s — %s", ae.Message, strings.Join(clauses, "; "))
			case "grooming_order_superseded":
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"grooming_order_superseded: %s — a NEWER approved grooming run (%v) has superseded this order. Start the campaign from that run instead, or set grooming_allow_superseded=true to build from the older ratified order deliberately",
					ae.Message, ae.Details["superseded_by"])
			case "grooming_order_supersession_undetermined":
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"grooming_order_supersession_undetermined: %s — the check could not PROVE that no newer approved grooming run exists, so it refused rather than silently building from a possibly-stale order. grooming_allow_superseded does NOT bypass this (it acknowledges a NAMED newer run, not a check that never finished): narrow the grooming workflow's run history so the scan can reach the end of it, then retry", ae.Message)
			case "grooming_order_supersession_unreadable":
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"grooming_order_supersession_unreadable: %s — a read the currency decision depends on failed: either the grooming run's own stages/artifacts/approvals or the supersession scan's candidate runs (the message names which). This is a backend read failure, not a stale order: retry, and do NOT reach for grooming_allow_superseded (it deliberately does not bypass this)", ae.Message)
			case "grooming_order_not_approved":
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"grooming_order_not_approved: %s — the grooming run's report was never ratified. Approve its groom stage's gate (or resolve the rejection on it) before feeding the order into a campaign", ae.Message)
			case "grooming_order_absent":
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"grooming_order_absent: %s — run %s shipped no grooming_report artifact, so it carries no priority order. Check the run id, or run the backlog_grooming workflow first", ae.Message, groomingRunID)
			case "grooming_run_not_found":
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"grooming_run_not_found: %s — no grooming run %s is visible to this token's workspace account. Check the id (a run in another account is reported identically to a missing one)", ae.Message, groomingRunID)
			case "grooming_order_repo_mismatch":
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"grooming_order_repo_mismatch: %s — that grooming run groomed a different repo than %s; a campaign can only be fed by an order for its own repo", ae.Message, repo)
			case "grooming_order_empty":
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"grooming_order_empty: %s — the ratified order names no issue in %s (every ordering entry was for another repo or another forge), so there is nothing to campaign", ae.Message, repo)
			case "grooming_order_invalid":
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"grooming_order_invalid: %s — the grooming run's report cannot be turned into a campaign order; re-run the grooming workflow to emit a well-formed report", ae.Message)
			case "issue_set_resolution_timeout":
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"issue_set_resolution_timeout: %s — %s", ae.Message, issueSetTimeoutRemedy(ae.Details))
			case "validation_failed":
				// The ONE validation_failed shape with an operator-actionable
				// remedy the generic wrapper cannot carry: an UNREGISTERED
				// `provider` (#3645). The backend names the accepted set in
				// details.registered, so surface it rather than making the
				// caller guess. Every OTHER validation_failed falls out of the
				// switch to the generic wrapper below, byte-unchanged.
				if field, _ := ae.Details["field"].(string); field == "provider" {
					return nil, StartCampaignOutput{}, fmt.Errorf(
						"validation_failed: %s — provider %v is not registered on this deployment; pass one of %v, or omit provider to take the repo's work-management conventions",
						ae.Message, ae.Details["got"], ae.Details["registered"])
				}
			case "provider_unimplemented":
				// Surface the backend's static-literal `remedy` VERBATIM (#3645).
				// It is the half of the refusal that is actionable, and it is
				// mode-dependent (deployment-not-wired vs resolved-id-not-
				// registered), so re-deriving it here would either duplicate the
				// server's branch or flatten the two modes into one wrong message.
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"provider_unimplemented: %s — the resolved work-item provider is %v and this deployment has registered %v; %v",
					ae.Message, ae.Details["provider"], ae.Details["registered"], ae.Details["remedy"])
			case "campaign_repo_unconfigured":
				return nil, StartCampaignOutput{}, fmt.Errorf(
					"campaign_repo_unconfigured: %s — this deployment has no campaign repository wired, so campaigns cannot be created", ae.Message)
			}
		}
		return nil, StartCampaignOutput{}, fmt.Errorf("create campaign: %w", err)
	}
	// Checkout hygiene (#5214), after the create so it can never change the
	// outcome; re-confined at probe time like start_run's.
	return nil, StartCampaignOutput{
		Campaign:         *created,
		CheckoutWarnings: r.checkoutWarningsFor(ctx, campaignCheckoutProbe, checkoutSurfaceCampaign, workingDir),
	}, nil
}

// --- fishhawk_start_campaign_item_run (E26.2 / #1481) ---

// StartCampaignItemRunInput is the fishhawk_start_campaign_item_run tool's
// input. campaign_id + issue_ref + workflow_id are required; workflow_ref,
// runner_kind and working_dir are optional. runner_kind OVERRIDES the
// campaign's recorded runner_kind (#4485); omitted, the backend resolves it
// from the campaign (recorded kind, else local for a working_dir binding, else
// github_actions), so it is deliberately never defaulted here. working_dir OVERRIDES the
// campaign's own binding (E48.87 / #2527) and is needed only when the campaign
// carries none — a local item with neither is refused working_dir_required by
// the backend, which is the only layer that can see the binding. There is
// deliberately no idempotency_key — the backend does not dedup this start, and
// the DAG eligibility gate already refuses a re-start against an already-running
// item, while the item-start claim (#5266) refuses a concurrent start before it
// mints. auto_dispatch is the operator's explicit ADR-104 Q3 host-dispatcher
// opt-in, never inferred.
type StartCampaignItemRunInput struct {
	CampaignID  string `json:"campaign_id" jsonschema:"the campaign UUID (from fishhawk_start_campaign)"`
	IssueRef    string `json:"issue_ref" jsonschema:"the campaign item's issue ref to start (must be one of the campaign's items and currently startable per the DAG: either eligible, or a deps-satisfied cancelled item, which is restarted with a fresh run)"`
	WorkflowID  string `json:"workflow_id" jsonschema:"the workflow id to run for this issue (e.g. 'feature_change')"`
	WorkflowRef string `json:"workflow_ref,omitempty" jsonschema:"OPTIONAL git ref to fetch the workflow spec at; omit for the repo's default branch"`
	RunnerKind  string `json:"runner_kind,omitempty" jsonschema:"OPTIONAL execution backend for this item run: 'local', 'github_actions' or 'gitlab_ci'. Omit it to inherit the campaign's recorded runner_kind; a campaign that records none gives 'local' when it binds working_dir, else github_actions. A value passed here is a per-item OVERRIDE recorded on the minted run. The result's runner_kind_resolution states the applied kind and its source"`
	// WorkingDir binds the minted run's local checkout (E48.69 / #2498) and is
	// an OVERRIDE of the campaign's own binding (E48.87 / #2527).
	WorkingDir string `json:"working_dir,omitempty" jsonschema:"OPTIONAL absolute path to the checkout this campaign item's run executes in, OVERRIDING the campaign's own working_dir binding. Needed only when the campaign carries NO binding (bind it once at fishhawk_start_campaign instead of repeating it here): omit it and the item run inherits the campaign's. A local item run whose campaign has no binding and that passes none is refused working_dir_required. A value that differs from the campaign binding is accepted as a deliberate override — use it when this one item genuinely executes in a different checkout. A non-absolute value is refused for any runner_kind. Over the HTTP MCP transport the path must resolve inside an operator-configured allowed checkout root (fishhawkd --mcp-allowed-roots / FISHHAWKD_MCP_ALLOWED_ROOTS, fishhawk-mcp --allowed-roots / FISHHAWK_MCP_ALLOWED_ROOTS); a path outside every root — or any path at all when no root is configured — is refused path_outside_allowed_roots."`
	// AutoDispatch is the operator's explicit host-dispatcher opt-in (#5266,
	// ADR-104 Q3), threaded to the request body only when true.
	AutoDispatch bool `json:"auto_dispatch,omitempty" jsonschema:"OPTIONAL, default false. true stamps the ADR-104 host-dispatcher mark on the minted run, so fishhawk-mcp host-dispatch spawns the item run's parked local stages; omit it to leave the run for an operator to dispatch. For an expedited (hotfix) item, pass true; an unmarked item run waits on a hand dispatch for every stage, including a fix-up the campaign driver routes. An operator opt-in: a run-bound agent token is refused run_token_forbidden"`
}

// StartCampaignItemRunOutput carries the minted run plus the linked campaign
// item (now running, with run_id set).
type StartCampaignItemRunOutput struct {
	Run  Run          `json:"run"`
	Item CampaignItem `json:"item"`
	// RunnerKindResolution states the runner kind the minted run was given and
	// the ladder rung that chose it (#4485). Deliberately NOT omitempty: the
	// ADR-077 floor tier re-installs only non-omitempty fields
	// (carryNonOmitemptyFields), so an omitempty field would vanish exactly when
	// the response is reduced hardest. Null only against a backend that predates
	// it.
	RunnerKindResolution *campaignRunnerKindResolution `json:"runner_kind_resolution" jsonschema:"the runner kind the minted run was given and why: source 'explicit' (this call's runner_kind), 'campaign' (the campaign's recorded runner_kind), 'campaign_working_dir' (the campaign records none but binds working_dir, so local) or 'default' (neither, so github_actions). Null only against a backend that predates it"`
	// CheckoutWarnings is the checkout-hygiene report on the minted run's bound
	// working_dir (#5214), in the campaign wording. Deliberately NOT omitempty,
	// for the same floor-tier reason as RunnerKindResolution: it is set before
	// bounding, so it counts against the byte budget, and its floorCarryTable
	// row (classComputed) itemises any reduction.
	CheckoutWarnings []string `json:"checkout_warnings" jsonschema:"the checkout-hygiene report on the minted run's bound working_dir: a dirty tree, uncommitted .fishhawk/ edits (INVISIBLE to the run until committed and pushed to the base branch: it fetches the workflow spec from the forge at workflow_ref, not from the checkout), or a HEAD that is detached, on another branch, or ahead of or behind the remote default branch as last fetched (refs/remotes/origin/HEAD). Advisory: never changes whether the run is minted. Null for a clean checkout on its base, a directory that is not a git checkout, or no binding"`
	// Elisions is the ADR-077 byte-bound block (#2510). This is the verb that
	// concretely broke on 2026-08-07 at 75,963 characters — a mutating verb
	// whose run had ALREADY been minted when the response failed to render — so
	// the row is reduced rather than the response rejected.
	Elisions *Elisions `json:"elisions,omitempty" jsonschema:"present only when the run row was reduced to fit the tool-result byte budget: the effective budget, the deepest tier applied, and one entry per omission with its class and the retrieval surface that returns AT LEAST the omitted content"`
}

// registerStartCampaignItemRun wires the fishhawk_start_campaign_item_run tool
// (E26.2 / #1481).
//
// Auth: a write tool — operator-side fhk_* tokens with scope write:campaigns
// (the backend handler calls requireWriteScope("write:campaigns")). A
// runner-bound fhm_* token surfaces a 403 as a tool error.
func registerStartCampaignItemRun(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_start_campaign_item_run",
		Description: strings.TrimSpace(`
Start a run for one startable campaign item and link it to the campaign. Use
this when fishhawk_get_campaign_status reports next_action "start_run" — to drive
a campaign locally yourself, instead of the backend auto-driver, so the campaign
tracks + DAG-gates each run as you push it to merge. It admits an item that is
either eligible (its dependencies have all succeeded) OR a deps-satisfied
cancelled/failed item, which it RESTARTS: the item is reset to pending and a
fresh run is minted, re-linked, and audited (campaign_issue_restarted) so its
dependents no longer stay blocked forever. A campaign that went TERMINAL-FAILED
because its LAST unsettled item failed is REOPENED by this verb: the campaign
flips back to running and the item is reset in ONE atomic step, so the item is
recoverable inside the campaign rather than stranded. A PAUSED campaign is not
reopened — resume it first (fishhawk_resume_campaign) — and a cancelled or
succeeded campaign is closed: drive the issue standalone with fishhawk_start_run.
On refusal it names the blocking
dependency; then it mints the run, links it, and moves the item to running. Poll
fishhawk_get_campaign_status again after starting — the status read settles each
run as it reaches terminal and advances the campaign in DAG order.

campaign_id, issue_ref, and workflow_id are required. runner_kind is OPTIONAL:
omit it to inherit the campaign's recorded runner_kind (bind 'local' once at
fishhawk_start_campaign); a campaign that records none gives 'local' when it
binds working_dir, else github_actions. A value passed here is a per-item
override recorded on the minted run. The result's runner_kind_resolution states
the applied kind and its source. working_dir is OPTIONAL and only OVERRIDES the
campaign's own binding: bind the checkout once at fishhawk_start_campaign and
every item run inherits it, so you do not repeat an identical absolute path per
item. Pass it here only when the campaign carries no binding, or when this one
item genuinely executes in a DIFFERENT checkout (a differing value is accepted as
a deliberate override, and the minted run row records what actually applied).
Whatever resolves binds the minted run, so
run_stage/dispatch_stage/run_children/drive_run for that item all inherit it.
checkout_warnings on the result reports a dirty or off-base bound checkout; an
uncommitted .fishhawk/ edit is invisible to the run until it is committed and
pushed, because the run fetches its spec from the forge at workflow_ref. An
item whose resolved runner_kind is local with neither a campaign binding nor a
per-item value is refused
working_dir_required rather than falling through to the client's cwd; a
non-absolute working_dir is refused for
any runner_kind. A write tool: needs an operator token with
write:campaigns scope (a runner-bound token is rejected 403
run_token_forbidden, with or without auto_dispatch). A running or
still-blocked item fails item_not_eligible (the detail names the unmet
dependency, or the run an already-linked item carries — drive that run); a
deps-satisfied autonomy:low (human-led) item fails item_human_led
instead — a human must lead it out of band, do not start an agent run; an
unknown issue_ref fails campaign_item_not_found; a PAUSED, CANCELLED or
SUCCEEDED campaign fails campaign_not_startable (a terminal-FAILED one does
NOT — this verb reopens it).

auto_dispatch is OPTIONAL (default false): pass true when this host's
fishhawk-mcp host-dispatch should spawn the item run's parked local stages;
omitted, the run waits for an operator dispatch. For an expedited (hotfix)
item, pass true; an unmarked item run waits on a hand dispatch for every stage,
including a fix-up the campaign driver routes. On a deployment that runs the
campaign driver, an eligible item needs no hand start: the driver starts it on
its next tick, so wait one interval and poll fishhawk_get_campaign_status.
Start by hand only beyond the driver's cap or on a driver-off deployment. A
race with the driver is safe: the backend claims the item before minting, so
only one starter mints. The loser mints nothing and fails item_not_eligible
"start in progress": do not retry, poll the status until the item carries a
run_id. If this call minted a run and then lost the item, the error names that
run and says whether the backend cancelled it.

A lost response (a transport error or client timeout, an unreadable body, or
an unmapped 5xx) reports "outcome unknown": the run may already exist and be
linked, so read fishhawk_get_campaign_status before retrying. A run_id on the
item means the start succeeded; with none, check fishhawk_list_runs before
starting again.
`),
	}, resolver.startCampaignItemRun)
}

// startCampaignItemRun is the tool handler.
func (r *runResolver) startCampaignItemRun(ctx context.Context, req *mcp.CallToolRequest, in StartCampaignItemRunInput) (*mcp.CallToolResult, StartCampaignItemRunOutput, error) {
	id, err := uuid.Parse(in.CampaignID)
	if err != nil {
		return nil, StartCampaignItemRunOutput{}, fmt.Errorf("campaign_id %q is not a valid UUID: %w", in.CampaignID, err)
	}
	if strings.TrimSpace(in.IssueRef) == "" {
		return nil, StartCampaignItemRunOutput{}, errors.New("issue_ref is required")
	}
	if strings.TrimSpace(in.WorkflowID) == "" {
		return nil, StartCampaignItemRunOutput{}, errors.New("workflow_id is required")
	}

	// working_dir guard (E48.69 / #2498), fired BEFORE the r.api round-trip so a
	// refusal dials no backend and mints no run. Transport-INDEPENDENT — the
	// issue's proposal 3 asks for a loud refusal rather than the stdio cwd
	// fall-through, so unlike start_run's HTTP-only admission check this fires on
	// stdio too.
	//
	// The local+OMITTED refusal that used to sit here MOVED to the backend as a
	// working_dir_required 400 (E48.87 / #2527, mapped below): an omitted value
	// is no longer necessarily missing — the CAMPAIGN may carry a binding this
	// run inherits, and the MCP layer cannot see it without a read. Only the
	// purely SYNTACTIC non-absolute refusal stays here, because it needs no I/O
	// and still dials nothing.
	workingDir := strings.TrimSpace(in.WorkingDir)
	if workingDir != "" && !filepath.IsAbs(workingDir) {
		// Refused for ANY runner_kind: a relative value would resolve against
		// the fishhawkd host's cwd, not the operator's project, and the run's
		// persisted binding would be poisoned.
		return nil, StartCampaignItemRunOutput{}, fmt.Errorf(
			"working_dir %q must be an absolute path: a relative path resolves against the fishhawkd host's cwd, not your project, so it is refused for any runner_kind; resolve your own checkout and pass its absolute path — it binds the minted run and every later stage inherits it", workingDir)
	}
	if workingDir != "" {
		// Confinement (E66.63 / #3589), before the dial that mints the run:
		// this value becomes the minted run's persisted binding, which every
		// later runner-spawning verb inherits.
		if err := r.confinePath("working_dir", workingDir); err != nil {
			return nil, StartCampaignItemRunOutput{}, err
		}
		workingDir = filepath.Clean(workingDir)
	}

	res, err := r.api.StartCampaignItemRun(ctx, id, in.IssueRef, in.WorkflowID, in.WorkflowRef, in.RunnerKind, workingDir, in.AutoDispatch)
	if err != nil {
		return nil, StartCampaignItemRunOutput{}, startCampaignItemRunError(id, in.IssueRef, err)
	} // Checkout hygiene (#5214) on the binding the minted run actually carries,
	// else this call's explicit value. Set BEFORE bounding (approval condition
	// C2), so the warnings count against the byte budget and the floor tier
	// carries them.
	probeDir := res.Run.WorkingDir
	if probeDir == "" {
		probeDir = workingDir
	}
	bounded, berr := boundRunRowOutput(
		StartCampaignItemRunOutput{
			Run: res.Run, Item: res.Item, RunnerKindResolution: res.RunnerKindResolution,
			CheckoutWarnings: r.checkoutWarningsFor(ctx, campaignCheckoutProbe, checkoutSurfaceCampaign, probeDir),
		}, res.Run.ID, r.responseBudget(req),
		func(o *StartCampaignItemRunOutput) []*Run { return []*Run{&o.Run} },
		func(o *StartCampaignItemRunOutput, e *Elisions) { o.Elisions = e },
		// The campaign id is not carried on the CampaignItem, so the floor's
		// stored pointer for a reduced `item` is threaded from here — the one call
		// site that knows it (#2576). It names the UNBOUNDED items enumeration.
		withFloorCarryPointer("item", func(field, reason string, omitted int) elidedField {
			return newStoredElision(field, reason, pointerCampaignItems(id.String()).retrievalPointer, omitted)
		}))
	if berr != nil {
		return nil, StartCampaignItemRunOutput{}, fmt.Errorf("bound start_campaign_item_run response: %w", berr)
	}
	return nil, bounded, nil
}

// startCampaignItemRunError renders a fishhawk_start_campaign_item_run
// failure. The code switch runs FIRST, so every mapped code stays definitive
// (including 502 campaign_run_start_failed, which mints nothing). Then a
// response that names an abandoned run (cancelled_run_id /
// cancel_failed_run_id on an otherwise unmapped code) reports that run's true
// outcome. Only after both does the outcome-unknown branch (#5266) take a
// lost response: a non-apiError (transport error or client timeout,
// unreadable body, undecodable 2xx) or an unmapped 5xx, where the start may
// already have minted and linked a run.
func startCampaignItemRunError(id uuid.UUID, issueRef string, err error) error {
	var ae *apiError
	if errors.As(err, &ae) {
		switch ae.Code {
		case "campaign_not_found":
			return fmt.Errorf(
				"campaign_not_found: no campaign with id %s — pass the id fishhawk_start_campaign returned", id)
		case "campaign_item_not_found":
			return fmt.Errorf(
				"campaign_item_not_found: %s — no campaign item with issue_ref %q; read its items via fishhawk_get_campaign_status", ae.Message, issueRef)
		case "item_not_eligible":
			return itemNotEligibleStartError(id, ae)
		case "item_human_led":
			return fmt.Errorf(
				"item_human_led: %s — this item is deps-satisfied but autonomy:low (human-led); a human must lead it out of band (do not start an agent run), then re-poll fishhawk_get_campaign_status", ae.Message)
		case "campaign_not_startable":
			// The two remaining causes, named truthfully (#2681): a terminal-FAILED
			// campaign is NOT one of them — this verb reopens it.
			return fmt.Errorf(
				"campaign_not_startable: %s — a PAUSED campaign must be resumed first (fishhawk_resume_campaign); a CANCELLED or SUCCEEDED campaign is closed, so drive the issue standalone with fishhawk_start_run (the campaign will not track it)", ae.Message)
		case "working_dir_required":
			// The rung-3 refusal, relocated server-side (E48.87 / #2527)
			// because only the backend can see the campaign's binding. Render
			// BOTH remedies: bind it once for the whole campaign, or pass it
			// for this one item.
			return fmt.Errorf(
				"working_dir_required: %s — this local item run has no checkout to execute in. Either bind working_dir ONCE on the campaign at fishhawk_start_campaign (every item run then inherits it), or pass an absolute working_dir for this item; resolve your own checkout, you are running inside one", ae.Message)
		case "campaign_run_start_failed":
			return fmt.Errorf(
				"campaign_run_start_failed: %s — could not resolve the installation or workflow spec; ensure the GitHub App is installed and the workflow_id exists at workflow_ref", ae.Message)
		case "campaign_repo_unconfigured":
			return fmt.Errorf(
				"campaign_repo_unconfigured: %s — this deployment has no campaign repository wired", ae.Message)
		case "campaign_run_start_incomplete":
			// The backend minted a run, failed to create its stages, never
			// linked it, and abandoned it (#5266). The outcome key says
			// whether the cancel landed.
			runID := detailString(ae.Details, "run_id")
			if cancelled := detailString(ae.Details, "cancelled_run_id"); cancelled != "" {
				return fmt.Errorf(
					"campaign_run_start_incomplete: %s — the backend minted run %s but could not create its stages, did not link it to the item, and cancelled it, so the item can be started again; confirm with fishhawk_get_campaign_status for campaign %s first (error_ref %s)", ae.Message, cancelled, id, ae.ErrorRef)
			}
			if live := detailString(ae.Details, "cancel_failed_run_id"); live != "" {
				return fmt.Errorf(
					"campaign_run_start_incomplete: %s — the backend minted run %s but could not create its stages and did not link it to the item; its cancel FAILED, so run %s is still live: cancel it with fishhawk_cancel_run before starting the item again, and check fishhawk_get_campaign_status for campaign %s (error_ref %s)", ae.Message, live, live, id, ae.ErrorRef)
			}
			return fmt.Errorf(
				"campaign_run_start_incomplete: %s — the backend minted run %q but could not create its stages and did not link it; the response named no cancel outcome, so check fishhawk_get_run_status for that run and fishhawk_get_campaign_status for campaign %s before starting the item again (error_ref %s)", ae.Message, runID, id, ae.ErrorRef)
		case "run_token_forbidden":
			return fmt.Errorf(
				"run_token_forbidden: %s — starting a campaign item run (with or without the auto_dispatch opt-in) is an operator action, and a run-bound agent token is refused; use an operator token with write:campaigns", ae.Message)
		}
		if msg, ok := abandonedItemRunClause(ae); ok {
			return fmt.Errorf("%s: %s — %s; check fishhawk_get_campaign_status for campaign %s before starting the item again (error_ref %s)", ae.Code, ae.Message, msg, id, ae.ErrorRef)
		}
		if ae.StatusCode < 500 {
			return fmt.Errorf("start campaign item run: %w", err)
		}
	}
	return fmt.Errorf(
		"outcome unknown: start campaign item run %s: %w — the response was lost or unmapped, so the run may already exist and be linked to the item, and a blind retry may be refused item_not_eligible. Check fishhawk_get_campaign_status for campaign %s: a run_id on the item means the start succeeded, so drive that run; with no run_id, check fishhawk_list_runs for the repo before starting again",
		issueRef, err, id)
}

// itemNotEligibleStartError renders a 409 item_not_eligible by the detail
// keys the backend's claim-before-mint start sets (#5266): an abandoned
// minted run (cancelled_run_id / cancel_failed_run_id), another starter's
// live claim (start_in_progress), or an item already linked to a run
// (run_id alone). Any other refusal keeps the plain DAG text.
func itemNotEligibleStartError(id uuid.UUID, ae *apiError) error {
	if msg, ok := abandonedItemRunClause(ae); ok {
		return fmt.Errorf("item_not_eligible: %s — %s", ae.Message, msg)
	}
	if detailBool(ae.Details, "start_in_progress") {
		if detailBool(ae.Details, "claim_budget_short") {
			return fmt.Errorf(
				"item_not_eligible: %s — this start's own item claim no longer covered the start and cleanup budgets, so no run was minted and the claim was released; poll fishhawk_get_campaign_status for campaign %s before starting the item again", ae.Message, id)
		}
		starter := detailString(ae.Details, "claim_starter")
		if starter == "" {
			starter = "another starter"
		}
		return fmt.Errorf(
			"item_not_eligible: %s — another start of this item is in progress (claimed by %s until %s) and this call minted nothing. Do not retry: poll fishhawk_get_campaign_status for campaign %s until the item carries a run_id, then drive that run", ae.Message, starter, detailString(ae.Details, "claim_expires_at"), id)
	}
	if runID := detailString(ae.Details, "run_id"); runID != "" {
		return fmt.Errorf(
			"item_not_eligible: %s — the item is already linked to run %s; drive that run (fishhawk_get_run_status %s) instead of starting another", ae.Message, runID, runID)
	}
	return fmt.Errorf(
		"item_not_eligible: %s — only an eligible item can be started; poll fishhawk_get_campaign_status and start the ref its next_action names", ae.Message)
}

// abandonedItemRunClause names a run this call minted and the backend then
// abandoned (#5266), by the response's outcome key: cancelled_run_id ONLY
// when the cancel succeeded, cancel_failed_run_id when the run is still live.
// It never says the run was cancelled for cancel_failed_run_id. ok is false
// when the response names no abandoned run.
func abandonedItemRunClause(ae *apiError) (string, bool) {
	winner := ""
	if w := detailString(ae.Details, "run_id"); w != "" && ae.Code == "item_not_eligible" {
		winner = " (the item is linked to run " + w + "; drive that run)"
	}
	if cancelled := detailString(ae.Details, "cancelled_run_id"); cancelled != "" {
		return "this call minted run " + cancelled + " but it ended unlinked from the item" + winner +
			", so the backend cancelled run " + cancelled, true
	}
	if live := detailString(ae.Details, "cancel_failed_run_id"); live != "" {
		return "this call minted run " + live + " but it ended unlinked from the item" + winner +
			", and the backend's cancel of it FAILED: run " + live + " is still live, so stop it with fishhawk_cancel_run", true
	}
	return "", false
}

// detailString reads a string detail value; a missing or non-string value
// reads "".
func detailString(details map[string]any, key string) string {
	v, _ := details[key].(string)
	return v
}

// detailBool reads a boolean detail value; a missing or non-bool value reads
// false.
func detailBool(details map[string]any, key string) bool {
	v, _ := details[key].(bool)
	return v
}

// registerGetCampaignStatus wires the fishhawk_get_campaign_status tool (read-only).
func registerGetCampaignStatus(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_get_campaign_status",
		Description: strings.TrimSpace(`
Snapshot a campaign's progress in one call — the operator-agent's "what does
the campaign need next" query. Use this after fishhawk_start_campaign and on
every drive tick: it returns the campaign row, its items, the engine's
readiness rollup (eligible/blocked/running/done/failed/cancelled/paused), the
server-computed next_action, and a next_actions block mapping that next_action
onto a legal operator move (start the next eligible run, resume a paused
campaign, attend a failed item, or wait). The campaign analogue of
fishhawk_get_run_status. Read-only.

Acceptance validates against a SINGLE shared preview slot, so a campaign's items
serialize on it. When any item is at or near the acceptance gate the response
carries an acceptance_slot block naming which head holds that slot and which
items are serialized behind it, so the contention is visible before you hit it.

When any item is in flight (running or paused with a run) the response carries a
scope_overlap block: per in-flight item, the OTHER in-flight items' runs (or their
decomposition slices) sharing files with it, from one live scope-overlap read per
item (at most 8; truncated beyond). Advisory: merging one of two overlapping items
while the other is mid-implement can strand it.

The response passes through a pending_amendments block (#4486): every PENDING
scope amendment on any run of the campaign — each item's linked run, whatever
the item state, plus its recovery and decomposition descendants — oldest first,
each with its issue_ref, stage_state and decision_live (true while the filing
stage has not settled, so its agent may still be waiting). Decide one with
fishhawk_decide_scope_amendment on amendment.run_id. The block is ABSENT when
the backend did not compute it (an older backend, a read failure, or a token
without read:audit) — not the same claim as items [] (none pending).

On the operator's stdio fishhawk-mcp, every awaiting block of kind
host_dispatcher is overlaid from the host dispatcher's status.json (paused,
capped, refusing, stale or absent read as human with the remedy in next_step;
unverified when it could not be checked) and carries a host_dispatch block.
A block the backend classified from the dispatcher's server heartbeat (#5489:
human host_dispatch_paused, host_dispatch_capped, host_dispatch_refused,
host_dispatch_budget_blocked or host_dispatcher_absent) passes through with
the backend's host_dispatcher block; the status.json overlay refines the
blocks the backend still classifies host_dispatcher.
An acceptance stage held for the implement review round reads system/in_flight
(#5298): from the dispatcher's implement_review_in_flight or
implement_review_not_started refusal or, before its first tick, from a pre-tick
round check that shares the overlay's read cap (past the cap it reads
unverified). Past 30 minutes the next_step names fishhawk_get_run_status and
fishhawk_rerun_review.
`),
	}, resolver.getCampaignStatus)
}

// getCampaignStatus is the tool handler.
func (r *runResolver) getCampaignStatus(ctx context.Context, _ *mcp.CallToolRequest, in GetCampaignStatusInput) (*mcp.CallToolResult, GetCampaignStatusOutput, error) {
	id, err := uuid.Parse(in.CampaignID)
	if err != nil {
		return nil, GetCampaignStatusOutput{}, fmt.Errorf("campaign_id %q is not a valid UUID: %w", in.CampaignID, err)
	}

	st, err := r.api.GetCampaignStatus(ctx, id)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Code == "campaign_not_found" {
			return nil, GetCampaignStatusOutput{}, fmt.Errorf(
				"campaign_not_found: no campaign with id %s — pass the id fishhawk_start_campaign returned", id)
		}
		return nil, GetCampaignStatusOutput{}, fmt.Errorf("get campaign status: %w", err)
	}
	// Host-dispatch status overlay (#5402): stdio operator process only, after
	// the successful backend read and before the output is built.
	r.overlayCampaignHostDispatch(ctx, st.Items)

	return nil, GetCampaignStatusOutput{
		Campaign:    st.Campaign,
		Items:       st.Items,
		Rollup:      st.Rollup,
		NextAction:  st.NextAction,
		NextActions: campaignNextActionsFor(st.Rollup, st.NextAction, st.Items),
		// Best-effort acceptance-slot visibility (E48.71 / #2503), computed from
		// the items AFTER the successful backend read so a campaign_not_found
		// still surfaces unchanged. Nil (block omitted) when no item is at or near
		// the acceptance gate.
		AcceptanceSlot: r.acceptanceSlotFor(ctx, st.Items),
		// Best-effort cross-run scope overlap among the in-flight items
		// (E83.60 / #4118), likewise after the successful backend read.
		ScopeOverlap:      r.campaignScopeOverlapFor(ctx, st.Items),
		DependencyRefresh: st.DependencyRefresh,
		DispatchHold:      st.DispatchHold,
		PendingAmendments: st.PendingAmendments,
		AutoStartRefusal:  st.AutoStartRefusal,
		// The repository all stop (ADR-151 D5, #5710), passed through.
		AllStop:            st.AllStop,
		AllStopUnavailable: st.AllStopUnavailable,
	}, nil
}

// registerAppendCampaignItems wires the fishhawk_append_campaign_items tool
// (E86.47 / #4358).
//
// Auth: a write tool — operator-side fhk_* tokens with write:campaigns scope.
func registerAppendCampaignItems(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_append_campaign_items",
		Description: strings.TrimSpace(`
Add issues to an existing campaign — including a RUNNING one — without
cancelling and rebuilding it. Each new ref is resolved on the tracker (native
blocked-by links and Depends-on lines) and queued after every existing item;
the dependency closure is re-validated under the campaign lock and the append is
recorded on the audit chain before it commits (an unrecordable append writes
nothing). A cycle is refused only when it passes through a NEW item; a NEW
item's dependency on a non-member refuses campaign_external_dependency unless
allow_external_blockers admits it (the item is then held blocked). Existing
members are not re-checked here: their tracker drift is observed and HELD by the
dependency refresh on the next fishhawk_get_campaign_status poll by a write:campaigns caller, or item start.
A write tool: needs an operator token with write:campaigns scope.
`),
	}, resolver.appendCampaignItems)
}

// appendCampaignItems is the tool handler.
func (r *runResolver) appendCampaignItems(ctx context.Context, _ *mcp.CallToolRequest, in appendCampaignItemsInput) (*mcp.CallToolResult, appendCampaignItemsOutput, error) {
	id, err := uuid.Parse(in.CampaignID)
	if err != nil {
		return nil, appendCampaignItemsOutput{}, fmt.Errorf("campaign_id %q is not a valid UUID: %w", in.CampaignID, err)
	}
	if len(in.Items) == 0 {
		return nil, appendCampaignItemsOutput{}, errors.New("items is required: name 1..50 issue refs to append")
	}
	res, err := r.api.AppendCampaignItems(ctx, id, in.Items, in.AllowExternalBlockers)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) {
			if remedy := appendCampaignItemsRemedy(ae); remedy != "" {
				return nil, appendCampaignItemsOutput{}, fmt.Errorf("%s: %s — %s", ae.Code, ae.Message, remedy)
			}
		}
		return nil, appendCampaignItemsOutput{}, fmt.Errorf("append campaign items: %w", err)
	}
	return nil, appendCampaignItemsOutput{
		Campaign:              res.Campaign,
		Appended:              res.Appended,
		SatisfiedDependencies: res.SatisfiedDependencies,
	}, nil
}

// appendCampaignItemsRemedy names the operator move for each append refusal
// code, reading the structured details where they carry the specifics.
func appendCampaignItemsRemedy(ae *apiError) string {
	switch ae.Code {
	case "campaign_external_dependency":
		return "a new item depends on an issue outside the campaign: append that issue in the same call, or pass allow_external_blockers:true to admit the edge (the item is then held blocked until the blocker is released)"
	case "campaign_dependency_cycle":
		return fmt.Sprintf("the append would close a dependency cycle through a new item (cycle: %s); break one edge on the tracker, then retry", detailStrings(ae.Details, "cycle", " -> "))
	case "campaign_item_duplicate":
		return fmt.Sprintf("already a campaign member (or named twice): %s; drop it from items and retry", detailStrings(ae.Details, "duplicates", ", "))
	case "campaign_not_appendable":
		return "the campaign is terminal (cancelled/succeeded/failed) and accepts no new items; start a new campaign with fishhawk_start_campaign"
	case "campaign_item_ref_invalid":
		return "pass each item as N, #N or issue:N"
	case "campaign_not_found":
		return "pass the id fishhawk_start_campaign returned"
	case "campaign_audit_unavailable":
		return "nothing was written; retry shortly"
	}
	return ""
}

// registerCampaignHotfix wires the fishhawk_campaign_hotfix tool (E83.100 /
// #4234).
//
// Auth: a write tool — operator-side fhk_* tokens with write:campaigns scope.
// The backend additionally refuses a run-bound (mcp:run:*) token and a
// delegated operator-agent token for the whole verb.
func registerCampaignHotfix(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_campaign_hotfix",
		Description: strings.TrimSpace(`
Add ONE urgent issue to a non-terminal campaign — including a RUNNING one — as
an EXPEDITED item at the head of its queue. Use this when a fix must jump the
campaign's queue; use fishhawk_append_campaign_items for ordinary additions.
The item runs under workflow (default hotfix_change, which must be declared by
the repository spec: an undeclared workflow refuses workflow_not_registered
naming the registered ones, never a silent fallback); any other workflow needs a
reason. The item declares no dependencies, counts in the campaign rollup like
any other item, is tagged expedited in fishhawk_get_campaign_status, and its
implement stage is promoted to the head of its local concurrency group.
hold_dispatch:true also HOLDS the campaign: new implement dispatches of its
other items are refused campaign_dispatch_held until the hotfix item or its run
is terminal, or 2 h pass (running stages continue; one hold per campaign).
Recorded on the audit chain before it commits. Operator-only: needs
write:campaigns, and run-bound and delegated operator-agent tokens are refused.
Start the expedited item with auto_dispatch: true so the host dispatcher drives it.
`),
	}, resolver.campaignHotfix)
}

// campaignHotfix is the tool handler.
func (r *runResolver) campaignHotfix(ctx context.Context, _ *mcp.CallToolRequest, in campaignHotfixInput) (*mcp.CallToolResult, campaignHotfixOutput, error) {
	id, err := uuid.Parse(in.CampaignID)
	if err != nil {
		return nil, campaignHotfixOutput{}, fmt.Errorf("campaign_id %q is not a valid UUID: %w", in.CampaignID, err)
	}
	if strings.TrimSpace(in.Issue) == "" {
		return nil, campaignHotfixOutput{}, errors.New("issue is required: name the ONE urgent issue to add (N, #N or issue:N)")
	}
	res, err := r.api.CampaignHotfix(ctx, id, campaignHotfixRequest{
		Issue:        in.Issue,
		Workflow:     in.Workflow,
		Reason:       in.Reason,
		HoldDispatch: in.HoldDispatch,
	})
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) {
			if remedy := campaignHotfixRemedy(ae); remedy != "" {
				return nil, campaignHotfixOutput{}, fmt.Errorf("%s: %s — %s", ae.Code, ae.Message, remedy)
			}
		}
		return nil, campaignHotfixOutput{}, fmt.Errorf("campaign hotfix: %w", err)
	}
	next := fmt.Sprintf("start it with fishhawk_start_campaign_item_run (issue_ref %s, workflow_id %s — the recorded workflow; any other is refused campaign_item_workflow_mismatch — and auto_dispatch: true, so the host dispatcher spawns every stage (plan, implement, a driver-routed fix-up, the merge-candidate verify-only pass) as for a driver-started item; without it each stage waits on fishhawk_dispatch_stage); it heads the queue, so fishhawk_get_campaign_status offers it first, and on a deployment running the campaign driver the driver starts it, already marked, on its next tick when the campaign is under its max_parallel cap",
		res.Item.IssueRef, res.Item.Workflow)
	if res.DispatchHold != nil {
		next += fmt.Sprintf(". The campaign is HELD until the hotfix is terminal or %s: other items' implement dispatches answer campaign_dispatch_held",
			res.DispatchHold.ExpiresAt.UTC().Format(time.RFC3339))
	}
	return nil, campaignHotfixOutput{
		Campaign:     res.Campaign,
		Item:         res.Item,
		DispatchHold: res.DispatchHold,
		NextStep:     next,
	}, nil
}

// campaignHotfixRemedy names the operator move for each hotfix refusal code,
// reading the structured details where they carry the specifics. The
// operator's free-text reason is never echoed into a remedy.
func campaignHotfixRemedy(ae *apiError) string {
	switch ae.Code {
	case "workflow_not_registered":
		return fmt.Sprintf("the repository spec on its default branch does not declare that workflow; registered: %s. Pass one of them as workflow (any workflow other than hotfix_change needs a reason), or declare hotfix_change in .fishhawk/workflows.yaml first",
			detailStrings(ae.Details, "registered", ", "))
	case "workflow_spec_invalid":
		return "the repository's .fishhawk/workflows.yaml on its default branch does not parse; fix it (fishhawk_validate) and retry. Nothing was written"
	case "workflow_spec_unavailable":
		return "the workflow could not be checked against the repository spec (forge read failed, or no GitHub client on this deployment); nothing was written, retry shortly"
	case "campaign_hold_active":
		return "the campaign already has an active dispatch hold (one per campaign); retry without hold_dispatch to add this item expedited but unheld, or wait for the holding hotfix to settle (fishhawk_get_campaign_status shows dispatch_hold)"
	case "campaign_item_duplicate":
		return fmt.Sprintf("already a campaign member: %s; a member cannot be re-added as a hotfix", detailStrings(ae.Details, "duplicates", ", "))
	case "campaign_not_appendable":
		return "the campaign is terminal (cancelled/succeeded/failed) and accepts no hotfix; drive the issue standalone with fishhawk_start_run"
	case "campaign_item_ref_invalid":
		return "pass issue as N, #N or issue:N"
	case "campaign_not_found":
		return "pass the id fishhawk_start_campaign returned"
	case "campaign_audit_unavailable":
		return "the audit chain could not record it, so nothing was written; retry shortly"
	case "dependency_check_failed":
		return "reading the campaign's dispatch hold failed, so nothing was written; retry shortly"
	case "run_token_forbidden":
		return "a run-bound agent token cannot add a campaign hotfix; it is an operator action — call it with an operator token holding write:campaigns"
	case "operator_agent_forbidden":
		return "a delegated operator-agent token cannot add a campaign hotfix; ask the human operator to run it under their own token"
	case "validation_failed":
		if field, _ := ae.Details["field"].(string); field == "reason" {
			return "pass a non-empty reason (at most 1000 bytes): any workflow other than hotfix_change needs one"
		}
	}
	return ""
}

// maxDropCampaignDependencyRefs mirrors the backend's maxDropDependencyRefs
// (server/campaign_drop_dependencies.go): the drop verb names 1..50 refs.
const maxDropCampaignDependencyRefs = 50

// dropCampaignDependenciesInput is the fishhawk_drop_campaign_dependencies
// tool's input.
type dropCampaignDependenciesInput struct {
	CampaignID string   `json:"campaign_id" jsonschema:"the non-terminal campaign UUID that owns the item"`
	Item       string   `json:"item" jsonschema:"the campaign item whose edges to drop (N, #N or issue:N); it must be pending or blocked with no linked run"`
	Refs       []string `json:"refs" jsonschema:"1..50 held depends_on refs to drop from the item (N, #N or issue:N), no duplicates. Each must already be in the item's depends_on and must target a NON-member issue (external) or a cancelled or failed member (cancelled_member); an edge onto any other member is refused, with no override. All or nothing"`
	Reason     string   `json:"reason,omitempty" jsonschema:"why the edge is released, at most 1000 bytes; recorded on the campaign_dependencies_dropped audit row"`
}

// dropCampaignDependenciesOutput carries the released edges and the item's
// eligibility after the drop.
type dropCampaignDependenciesOutput struct {
	Campaign          Campaign                    `json:"campaign"`
	Item              CampaignItem                `json:"item" jsonschema:"the item after the drop: depends_on no longer carries the dropped refs"`
	Dropped           []droppedCampaignDependency `json:"dropped" jsonschema:"the released edges, one per ref, each with its shape"`
	Eligibility       string                      `json:"eligibility" jsonschema:"the item's bucket after the drop: eligible, human_led, blocked, or the item's state when it is in none of them"`
	RemainingBlockers []string                    `json:"remaining_blockers" jsonschema:"the item's depends_on refs whose target has not succeeded (an external ref never has); always an array"`
	NextStep          string                      `json:"next_step" jsonschema:"what to do with the item now"`
}

// registerDropCampaignDependencies wires the fishhawk_drop_campaign_dependencies
// tool (E86.95 / #4512).
//
// Auth: a write tool — operator-side fhk_* tokens with write:campaigns scope.
// The backend additionally refuses a run-bound (mcp:run:*) token; a delegated
// operator-agent token is admitted, as on the append verb.
func registerDropCampaignDependencies(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_drop_campaign_dependencies",
		Description: strings.TrimSpace(`
Release named held depends_on edges from ONE not-yet-started campaign item. Use
this when an item is held blocked by an edge that will never clear on its own:
an external (non-member) blocker the operator has decided not to wait for, or a
member that was cancelled or failed. The dependency refresh is monotone and
never removes an edge; this verb is the only release. Name the item and the
exact refs: each must already be held, the item must be pending or blocked with
no linked run, and the campaign must be non-terminal. An edge onto a pending,
blocked, running, paused, replanning or succeeded member is refused, with no
override. The drop is all or nothing, is RECORDED so the refresh never re-adds
it (a later restart of a dropped cancelled member does not restore the edge),
and is written to the audit chain before it commits (an unrecordable drop writes
nothing). Operator-only: needs write:campaigns, and a run-bound token is refused.
`),
	}, resolver.dropCampaignDependencies)
}

// dropCampaignDependencies is the tool handler.
func (r *runResolver) dropCampaignDependencies(ctx context.Context, _ *mcp.CallToolRequest, in dropCampaignDependenciesInput) (*mcp.CallToolResult, dropCampaignDependenciesOutput, error) {
	id, err := uuid.Parse(in.CampaignID)
	if err != nil {
		return nil, dropCampaignDependenciesOutput{}, fmt.Errorf("campaign_id %q is not a valid UUID: %w", in.CampaignID, err)
	}
	if strings.TrimSpace(in.Item) == "" {
		return nil, dropCampaignDependenciesOutput{}, errors.New("item is required: name the campaign item whose edges to drop (N, #N or issue:N)")
	}
	if len(in.Refs) == 0 || len(in.Refs) > 50 {
		return nil, dropCampaignDependenciesOutput{}, fmt.Errorf("refs must name between 1 and %d held depends_on refs (got %d)", maxDropCampaignDependencyRefs, len(in.Refs))
	}
	res, err := r.api.DropCampaignDependencies(ctx, id, dropCampaignDependenciesRequest{
		Item:   in.Item,
		Refs:   in.Refs,
		Reason: in.Reason,
	})
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) {
			if remedy := dropCampaignDependenciesRemedy(ae); remedy != "" {
				return nil, dropCampaignDependenciesOutput{}, fmt.Errorf("%s: %s — %s", ae.Code, ae.Message, remedy)
			}
		}
		return nil, dropCampaignDependenciesOutput{}, fmt.Errorf("drop campaign dependencies: %w", err)
	}
	dropped := res.Dropped
	if dropped == nil {
		dropped = []droppedCampaignDependency{}
	}
	remaining := res.RemainingBlockers
	if remaining == nil {
		remaining = []string{}
	}
	return nil, dropCampaignDependenciesOutput{
		Campaign:          res.Campaign,
		Item:              res.Item,
		Dropped:           dropped,
		Eligibility:       res.Eligibility,
		RemainingBlockers: remaining,
		NextStep:          dropCampaignDependenciesNextStep(res.Item.IssueRef, res.Eligibility, remaining),
	}, nil
}

// dropCampaignDependenciesNextStep names the operator's move after a drop.
func dropCampaignDependenciesNextStep(issueRef, eligibility string, remaining []string) string {
	switch eligibility {
	case "eligible":
		return fmt.Sprintf("%s is eligible: start it with fishhawk_start_campaign_item_run, or on a deployment running the campaign driver the driver starts it on its next tick when the campaign is under its max_parallel cap", issueRef)
	case "human_led":
		return fmt.Sprintf("%s is released but human-led: drive it by hand with fishhawk_start_campaign_item_run", issueRef)
	case "blocked":
		return fmt.Sprintf("%s is still blocked by %s; drop another held edge with this tool, or wait for those items to succeed", issueRef, strings.Join(remaining, ", "))
	}
	return fmt.Sprintf("%s is %s; read fishhawk_get_campaign_status for what it waits on", issueRef, eligibility)
}

// dropCampaignDependenciesRemedy names the operator move for every code the
// drop verb's error map (server/campaign_drop_dependencies.go mapDropError)
// and refusal ladder answer, reading the structured details where they carry
// the specifics. The operator's free-text reason is never echoed into a remedy.
func dropCampaignDependenciesRemedy(ae *apiError) string {
	switch ae.Code {
	case "campaign_audit_unavailable":
		return "the audit chain could not record the drop, so nothing was dropped; retry shortly"
	case "campaign_item_started":
		return fmt.Sprintf("the item has started (state %s, linked run %t); a started item's dependencies are no longer its gate and cannot be dropped",
			detailOr(ae.Details, "state"), detailBool(ae.Details, "linked"))
	case "campaign_dependency_not_held":
		return fmt.Sprintf("only a held edge can be dropped: %s is not in the item's depends_on (%s); read fishhawk_get_campaign_status, which lists the held edges. An edge the status read holds pending a record cannot be dropped until a refresh records it",
			detailStrings(ae.Details, "refs", ", "), detailStrings(ae.Details, "depends_on", ", "))
	case "campaign_dependency_drop_unsafe":
		return fmt.Sprintf("these targets are live campaign members: %s. There is no override: wait for each to succeed, or cancel it first and drop the edge as cancelled_member",
			formatUnsafeDropTargets(ae.Details["targets"]))
	case "campaign_not_found":
		return "pass the id fishhawk_start_campaign returned"
	case "campaign_item_not_found":
		return "the campaign has no such item; read fishhawk_get_campaign_status for its members and pass one as item"
	case "campaign_terminal":
		return "the campaign is terminal (cancelled/succeeded/failed); its items are no longer dispatched, so there is nothing to release"
	case "campaign_item_ref_invalid":
		return "pass item and every ref as N, #N or issue:N"
	case "validation_failed":
		return "name item, and 1..50 distinct refs, with a reason of at most 1000 bytes; nothing was dropped"
	case "run_token_forbidden":
		return "a run-bound agent token cannot drop campaign dependencies; releasing a held edge is an operator action — call it with an operator token holding write:campaigns"
	case "internal_error":
		return "an unexpected server error; read fishhawk_get_campaign_status, and if the item still holds the ref, retry"
	}
	return ""
}

// detailOr reads a string detail, rendering a missing one as "?".
func detailOr(details map[string]any, key string) string {
	if v := detailString(details, key); v != "" {
		return v
	}
	return "?"
}

// formatUnsafeDropTargets renders the unsafe-drop targets detail ([{ref,
// state}], decoded as []any) as "issue:5 (pending), ..."; a missing or
// malformed value renders as "?".
func formatUnsafeDropTargets(raw any) string {
	targets, ok := raw.([]any)
	if !ok || len(targets) == 0 {
		return "?"
	}
	parts := make([]string, 0, len(targets))
	for _, t := range targets {
		m, ok := t.(map[string]any)
		if !ok {
			parts = append(parts, "?")
			continue
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", detailOr(m, "ref"), detailOr(m, "state")))
	}
	return strings.Join(parts, ", ")
}

// detailStrings renders a []string-shaped detail (decoded as []any) for an
// error message; a missing or wrong-typed value renders as "?".
func detailStrings(details map[string]any, key, sep string) string {
	raw, ok := details[key].([]any)
	if !ok || len(raw) == 0 {
		return "?"
	}
	parts := make([]string, 0, len(raw))
	for _, v := range raw {
		parts = append(parts, fmt.Sprint(v))
	}
	return strings.Join(parts, sep)
}

// registerResumeCampaign wires the fishhawk_resume_campaign tool (E25.7 hand-back).
//
// Auth: a write tool — operator-side fhk_* tokens with write:campaigns scope.
func registerResumeCampaign(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_resume_campaign",
		Description: strings.TrimSpace(`
Hand a paused campaign back to the auto-driver. Use this when the campaign's
next_action is "resume" — the driver paged a human at a run gate (E25.7) and
the campaign (or an item) is paused awaiting that hand-off. Once you have
handled the gate, this flips the paused campaign and every paused item back to
running so the next driver tick re-engages. The campaign counterpart to
fishhawk_resume_run. A write tool: needs an operator token with write:campaigns
scope. When nothing is paused on either axis the backend returns
campaign_not_paused (there is nothing to resume).
`),
	}, resolver.resumeCampaign)
}

// resumeCampaign is the tool handler.
func (r *runResolver) resumeCampaign(ctx context.Context, _ *mcp.CallToolRequest, in ResumeCampaignInput) (*mcp.CallToolResult, ResumeCampaignOutput, error) {
	id, err := uuid.Parse(in.CampaignID)
	if err != nil {
		return nil, ResumeCampaignOutput{}, fmt.Errorf("campaign_id %q is not a valid UUID: %w", in.CampaignID, err)
	}

	updated, err := r.api.ResumeCampaign(ctx, id)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) {
			switch ae.Code {
			case "campaign_not_paused":
				return nil, ResumeCampaignOutput{}, fmt.Errorf(
					"campaign_not_paused: nothing to resume — no item and not the campaign itself is paused on campaign %s. Poll fishhawk_get_campaign_status: a resume is only legal when the next_action is 'resume'", id)
			case "campaign_not_found":
				return nil, ResumeCampaignOutput{}, fmt.Errorf(
					"campaign_not_found: no campaign with id %s — pass the id fishhawk_start_campaign returned", id)
			}
		}
		return nil, ResumeCampaignOutput{}, fmt.Errorf("resume campaign: %w", err)
	}
	return nil, ResumeCampaignOutput{Campaign: *updated}, nil
}

// registerCancelCampaign wires the fishhawk_cancel_campaign tool (#2355).
//
// Auth: a write tool — operator-side fhk_* tokens with write:campaigns scope.
func registerCancelCampaign(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_cancel_campaign",
		Description: strings.TrimSpace(`
Cancel a campaign. Use this to cleanly shut down an abandoned or rebuilt
campaign so it stops showing as live work in the campaign list. It marks the
campaign AND every one of its unfinished (non-terminal) items cancelled, so an
orphaned campaign left in 'running' from a rebuild workaround no longer looks
indistinguishable from a real in-flight campaign.

It deliberately does NOT cancel the campaign's linked RUNS — a run still in
flight keeps running. Cancel individual runs with fishhawk_cancel_run; this verb
only cancels the campaign and its item rows. A write tool: needs an operator
token with write:campaigns scope (a runner-bound token is rejected 403). An
already-terminal campaign (succeeded/failed/cancelled) returns
campaign_not_cancellable; an unknown id returns campaign_not_found. The verb is
idempotent and convergent — re-invoking after a partial failure completes the
cancellation.
`),
	}, resolver.cancelCampaign)
}

// cancelCampaign is the tool handler.
func (r *runResolver) cancelCampaign(ctx context.Context, _ *mcp.CallToolRequest, in CancelCampaignInput) (*mcp.CallToolResult, CancelCampaignOutput, error) {
	id, err := uuid.Parse(in.CampaignID)
	if err != nil {
		return nil, CancelCampaignOutput{}, fmt.Errorf("campaign_id %q is not a valid UUID: %w", in.CampaignID, err)
	}

	updated, err := r.api.CancelCampaign(ctx, id)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) {
			switch ae.Code {
			case "campaign_not_cancellable":
				return nil, CancelCampaignOutput{}, fmt.Errorf(
					"campaign_not_cancellable: campaign %s is already terminal (succeeded/failed/cancelled) — there is nothing to cancel", id)
			case "campaign_not_found":
				return nil, CancelCampaignOutput{}, fmt.Errorf(
					"campaign_not_found: no campaign with id %s — pass the id fishhawk_start_campaign returned", id)
			}
		}
		return nil, CancelCampaignOutput{}, fmt.Errorf("cancel campaign: %w", err)
	}
	return nil, CancelCampaignOutput{Campaign: *updated}, nil
}

// issueSetTimeoutRemedy renders the operator-actionable half of the 504
// issue_set_resolution_timeout refusal (E54.59 / #3113): how far the server's
// bounded resolution got, and what to do about it.
//
// The remedy BRANCHES on whether the server could prove a value that fits. The
// backend OMITS suggested_grooming_order_limit when its SuggestedLimit is 0 —
// "no value could be PROVEN to fit" — so this must not invent a number in that
// case; it says so plainly and offers bisection instead. Shipping a 0 as a
// suggestion would advise the operator to request nothing.
//
// Detail values arrive as JSON numbers, which encoding/json decodes into a
// map[string]any as float64 and NOT int, so every read goes through
// detailInt. A missing or wrong-typed value degrades to naming the code and
// the generic remedy rather than rendering a bogus count — this is the
// wrong-detail-type failure mode that testing the two ends separately would
// let pass, which is why the cross-boundary test drives the REAL server's
// response through the REAL decoder into this function.
func issueSetTimeoutRemedy(details map[string]any) string {
	var b strings.Builder
	resolved, resolvedOK := detailInt(details, "resolved")
	total, totalOK := detailInt(details, "items_total")
	if resolvedOK && totalOK {
		fmt.Fprintf(&b, "the server resolved %d of %d issues", resolved, total)
	} else {
		b.WriteString("the server's issue-set resolution did not finish")
	}
	if budget, ok := detailInt(details, "budget_seconds"); ok {
		fmt.Fprintf(&b, " within its %ds issue-set budget", budget)
	} else {
		b.WriteString(" within its issue-set budget")
	}
	if suggested, ok := detailInt(details, "suggested_grooming_order_limit"); ok && suggested > 0 {
		fmt.Fprintf(&b, ". Retry with grooming_order_limit=%d — that many items provably fit within the budget — or raise the deploy's FISHHAWKD_ISSUE_SET_RESOLUTION_BUDGET", suggested)
	} else {
		// No proven-fitting value: say so rather than inventing one.
		b.WriteString(". The server could not prove ANY item count that fits, so it suggests no number: bisect with grooming_limit (halve it and retry until the campaign assembles), or raise the deploy's FISHHAWKD_ISSUE_SET_RESOLUTION_BUDGET")
	}
	return b.String()
}

// detailInt reads an integer out of an *apiError Details map. JSON numbers
// decode into map[string]any as float64 (encoding/json), so a plain int type
// assertion NEVER matches on the wire path; both forms are accepted so a
// hand-built map in a unit test behaves the same as a decoded response. Any
// other type — or an absent key — reports absent, so callers degrade rather
// than render a zero they would have to explain.
func detailInt(details map[string]any, key string) (int, bool) {
	switch v := details[key].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	default:
		return 0, false
	}
}

// formatDanglingEdges renders the campaign_dangling_dependency details' edge
// list into the operator message. The details map is decoded JSON, so the edges
// arrive as []any of strings; a missing or oddly-shaped list yields "" rather
// than a panic or a misleading empty-bracket render.
func formatDanglingEdges(edges []any) string {
	if len(edges) == 0 {
		return ""
	}
	parts := make([]string, 0, len(edges))
	for _, e := range edges {
		if s, ok := e.(string); ok {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// unreadableRemedyClause renders the DropTargetStateUnreadable remedy, naming the
// unreadable edges (#2956) — where the clause previously named none — and
// appending the cross-repo `unparsable:` explanation ONLY when at least one
// rendered edge actually carries that prefix (operator condition 5). The common
// cause of an unreadable edge is a TRANSIENT forge-read failure on a numeric
// target, which renders `issue:N`; labelling that a cross-repo cause would be
// misleading noise, so the explanation is conditional on a real `unparsable:`
// edge being present in the rendered list.
func unreadableRemedyClause(edges []any) string {
	base := "a depends_on target's state could not be read" + formatDanglingEdges(edges) +
		", so assembly refused rather than assume satisfaction; retry"
	if danglingEdgesHaveUnparsable(edges) {
		base += " — an `unparsable:<digest>:` target is a depends_on token that is not a same-repo issue number (e.g. a cross-repo ref), which Fishhawk cannot resolve"
	}
	return base
}

// danglingEdgesHaveUnparsable reports whether at least one rendered dangling edge
// carries the `unparsable:` prefix (a cross-repo / unparseable depends_on token),
// so the cross-repo explanation is emitted only when it actually applies (#2956,
// operator condition 5). The edges arrive as decoded JSON ([]any of strings).
func danglingEdgesHaveUnparsable(edges []any) bool {
	for _, e := range edges {
		if s, ok := e.(string); ok && strings.Contains(s, "unparsable:") {
			return true
		}
	}
	return false
}

// campaignSupportedSources reads the backend's campaign_sources_supported detail
// (#3648) out of an *apiError Details map. The list decodes from JSON as []any of
// strings; an absent key or wrong-typed value yields an empty slice, which the
// remedy renderers treat identically to "serves no source" so an older backend
// (no such detail) and a genuinely-capability-less provider both fall back to the
// same honest remedy.
func campaignSupportedSources(details map[string]any) []string {
	raw, ok := details["campaign_sources_supported"].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// sourcesContain reports whether the decoded campaign source list names src.
func sourcesContain(sources []string, src string) bool {
	for _, s := range sources {
		if s == src {
			return true
		}
	}
	return false
}

// campaignSourcesRemedy renders the operator-actionable remedy for a 501
// capability refusal (epic_children_unsupported / issue_set_resolution_unsupported),
// naming ONLY the sources the resolved provider actually serves (#3648). When it
// serves NEITHER — a File-only provider (GitLab was one until #3658), or an older
// backend that shipped no detail — it advertises NO mode that also 501s and points
// at standalone runs instead: the empty-sources string deliberately names neither
// `items` nor `epic_ref`, which is what the empty-sources test asserts the ABSENCE
// of (operator condition 1).
func campaignSourcesRemedy(details map[string]any) string {
	sources := campaignSupportedSources(details)
	hasEpic := sourcesContain(sources, "epic_ref")
	hasItems := sourcesContain(sources, "items")
	switch {
	case hasEpic && hasItems:
		return "this provider serves both campaign sources: decompose an epic (pass epic_ref) or assemble over an explicit issue list (pass items)"
	case hasItems:
		return "this provider serves the items campaign source: pass an explicit issue list as items to assemble the campaign"
	case hasEpic:
		return "this provider serves the epic-decomposition campaign source: pass an epic reference to decompose"
	default:
		return "this work-item provider serves no campaign source yet, so a campaign cannot be assembled here; drive each issue standalone with fishhawk_start_run"
	}
}

// groupEpicRemedy renders the operator-actionable remedy for a
// campaign_epic_ref_group_unsupported refusal (#3648). A GitLab group epic cannot
// be decomposed, so the ONLY alternative is items mode — recommended ONLY when the
// resolved provider serves it (operator condition 1). When it does not, the remedy
// points at standalone runs, never at an items mode that would also 501.
func groupEpicRemedy(details map[string]any) string {
	if sourcesContain(campaignSupportedSources(details), "items") {
		return "a GitLab group epic is a Premium group-level object Fishhawk does not decompose; assemble the campaign over the epic's child issues by passing them as items with no epic_ref"
	}
	return "a GitLab group epic is a Premium group-level object Fishhawk does not decompose, and this work-item provider serves no items campaign source yet, so its child issues cannot be assembled here; drive each issue standalone with fishhawk_start_run"
}
