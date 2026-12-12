package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt"
	workmgmtgithub "github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt/github"
)

// Campaign list pagination bounds, mirroring runsDefaultLimit / runsMaxLimit.
const (
	campaignsDefaultLimit = 50
	campaignsMaxLimit     = 200
)

// Issue-set resolution budget (E54.59 / #3113). The no-epic campaign source
// resolves each named issue's depends_on through the forge, so a full ratified
// grooming order costs one forge round-trip per item (plus one per distinct
// out-of-set target). Before this the path had NO server-side deadline at all —
// server.go sets ReadHeaderTimeout only, no WriteTimeout, no TimeoutHandler — so
// the MCP client's own 30s http.Client wall was what gave up, producing a bare
// transport error carrying no counts. #3113's original Summary diagnosed a
// server-side 30s deadline on this path; that diagnosis was WRONG.
//
// DefaultIssueSetResolutionBudget is the shipped budget;
// MaxIssueSetResolutionBudget is the PERMITTED MAXIMUM. Both are exported
// because two other surfaces are pinned against them: fishhawkd names both
// numbers in its startup refusal, and the MCP client's issue-set http.Client
// timeout is set above MaxIssueSetResolutionBudget so the client can never be
// what gives up first.
//
// MaxIssueSetResolutionBudget is a CONSTRUCTION-LEVEL ceiling, not merely a
// flag check: issueSetResolutionBudget() clamps to it at the READ site, so no
// Config construction path — a test, an embedded use, a second binary — can
// exceed it (operator condition 1(a)).
const (
	DefaultIssueSetResolutionBudget = 120 * time.Second
	MaxIssueSetResolutionBudget     = 10 * time.Minute
)

// issueSetResolutionBudget resolves the no-epic resolution budget at the READ
// site: the default for a non-positive Config value, and otherwise the
// configured value CLAMPED to MaxIssueSetResolutionBudget.
//
// The clamp is here rather than only in fishhawkd's flag handling because a
// startup refusal in one entry point is not a construction-level guarantee —
// server.Config is an exported struct any caller can build. Clamping where the
// value is CONSUMED makes "the effective budget never exceeds
// MaxIssueSetResolutionBudget" true however the Config was built, which is what
// the MCP client's timeout relationship rests on.
func (s *Server) issueSetResolutionBudget() time.Duration {
	if s.cfg.IssueSetResolutionBudget <= 0 {
		return DefaultIssueSetResolutionBudget
	}
	if s.cfg.IssueSetResolutionBudget > MaxIssueSetResolutionBudget {
		return MaxIssueSetResolutionBudget
	}
	return s.cfg.IssueSetResolutionBudget
}

// campaignSourcesSupported reports which campaign SOURCES the resolved provider
// can serve, in a fixed order ("epic_ref", "items"), computed purely from
// COMPILE-TIME capability assertions (#3648). It returns a non-nil empty slice
// when the provider implements neither (a File-only provider such as jira), so
// NEITHER campaign mode works on it (operator condition 1). The gitlab provider
// implements both since #3658, so it reports ["epic_ref","items"] with no
// change here. The doctor work_item_provider rung reports the same list as
// campaign_sources (onboarding.go).
//
// The returned list is product-owned static enum data derived only from type
// assertions — never from an error, a subprocess, or a third-party response —
// so it satisfies redactableDetailKeys' membership rule and can ride a 5xx
// refusal's details (the two 501 capability refusals enrich themselves with it).
func campaignSourcesSupported(p workmgmt.Provider) []string {
	sources := make([]string, 0, 2)
	if _, ok := p.(workmgmt.EpicChildrenQuerier); ok {
		sources = append(sources, "epic_ref")
	}
	if _, ok := p.(workmgmt.IssueSetDependencyResolver); ok {
		sources = append(sources, "items")
	}
	return sources
}

// campaignResponse is the JSON shape POST /v0/campaigns and
// GET /v0/campaigns/{id} return. Field names + types match
// docs/api/v0.openapi.yaml's `Campaign` schema exactly, mirroring
// runResponse (runs.go) so there's never a translation step between the
// OpenAPI doc and the wire format.
type campaignResponse struct {
	ID      uuid.UUID `json:"id"`
	Repo    string    `json:"repo"`
	EpicRef string    `json:"epic_ref"`
	State   string    `json:"state"`
	// PausePolicy is the operator-chosen pause behavior on a gate hand-off
	// (E25.7): pause_campaign (block the whole campaign, the default) or
	// pause_item (continue-others). Always normalized (never empty) on a
	// persisted campaign.
	PausePolicy string `json:"pause_policy"`
	// OperatorAgent is the OPTIONAL campaign-level operator_agent delegation
	// override (E25.12 / #1451): when present it wins WHOLESALE as the
	// outermost rung of the resolution ladder (campaign > gate > workflow) for
	// every issue-run of the campaign. Surfaced as the raw JSON block the
	// campaign was created with (omitted when the campaign carries no override,
	// the unchanged-behavior default). Because it wins wholesale for every
	// issue-run, the campaign block IS each issue-run's effective contract when
	// present.
	OperatorAgent json.RawMessage `json:"operator_agent,omitempty"`
	// WorkingDir is the OPTIONAL campaign-level checkout binding (E48.87 /
	// #2527): the absolute path every item run minted from this campaign
	// inherits when the per-item call passes none. omitempty so an unbound
	// campaign carries no working_dir key — the same convention runResponse
	// uses for the run-level binding.
	WorkingDir string `json:"working_dir,omitempty"`
	// RunnerKind is the OPTIONAL campaign-level runner kind (#4485): the
	// runner_kind every item run minted from this campaign inherits when the
	// per-item call passes none. omitempty so a campaign with no recorded kind
	// carries no runner_kind key (its item runs then resolve 'local' from a
	// working_dir binding, else the github_actions default).
	RunnerKind string    `json:"runner_kind,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	// Idempotent is set true ONLY on an idempotent-replay response: a POST
	// /v0/campaigns whose Idempotency-Key resolved to an existing campaign,
	// returned 200 instead of minting a duplicate at 201 (E25.13 / #1455).
	// omitempty so a fresh create (201), GET, list, and status responses carry
	// no idempotent key — same convention as the ship-artifact endpoints
	// (plan/pull-request/deployment).
	Idempotent bool `json:"idempotent,omitempty"`
	// GroomingSource is the DURABLE provenance of a campaign created from an
	// approved grooming run's ratified order (E54.6 / #2238): the source
	// run/stage/artifact, the report's content hash, the ordered refs, the named
	// exclusions, the applied limit and any acknowledged supersession. Read back
	// from the campaigns.grooming_source column, so it is carried by GET and
	// list responses too — not just the create response. Omitted (omitempty) for
	// every epic_ref / explicit-items campaign.
	GroomingSource json.RawMessage `json:"grooming_source,omitempty"`
	// SatisfiedDependencies are the depends_on edges elided at assembly because
	// their out-of-set target was already closed-and-completed (#2953). Like
	// Idempotent it is a CREATE-response-only assembly artifact: it is not
	// persisted (no column), so GET/list responses omit it. omitempty so a
	// campaign that elided nothing (and every read) carries no key.
	SatisfiedDependencies []satisfiedDependencyPayload `json:"satisfied_dependencies,omitempty"`
	// AdmissionScreen is the ADVISORY admission screen (#3649): candidates
	// declared `runnable:no` and candidates whose title/body names a path the
	// repo's implement-stage forbidden_paths forbid. Carried by the create
	// response and by the preview response (#5221); never persisted, so
	// GET/list omit it, and omitted when the screen found nothing — except a
	// findings-empty block when the spec does not define the driver workflow
	// (#5267). It never blocks or alters the create or the preview.
	AdmissionScreen *campaignAdmissionScreenPayload `json:"admission_screen,omitempty"`
	// Warnings names every item whose depends_on relies on a legacy free-text
	// `Depends on:` line rather than the tracker's native relation (#4028).
	// CREATE-response-only like SatisfiedDependencies (never persisted, so
	// GET/list and an idempotent replay omit it), omitted when no edge is
	// legacy_text. Informational: the create is never refused on a warning.
	Warnings []campaignDependencyWarning `json:"warnings,omitempty"`
}

// satisfiedDependencyPayload is one elided-because-already-satisfied depends_on
// edge in the create response (#2953): the depending issue (from) → the
// already-completed target (to), plus the target's OBSERVED state so an operator
// can tell "this dependency is done" from "this dependency was ignored". Mirrors
// docs/api/v0.openapi.yaml's SatisfiedDependency schema.
type satisfiedDependencyPayload struct {
	From        int    `json:"from"`
	To          int    `json:"to"`
	State       string `json:"state"`
	StateReason string `json:"state_reason"`
	// Source is where the elided edge was read from (#4028): native or
	// legacy_text. omitempty so an edge from a provider that predates source
	// tagging keeps its pre-#4028 wire shape.
	Source string `json:"source,omitempty"`
}

// legacyTextDependencyWarningCode is the code every campaignDependencyWarning
// carries (#4028). It is the only warning code today.
const legacyTextDependencyWarningCode = "legacy_text_dependency"

// campaignDependencyWarning is one item whose depends_on relies on at least one
// legacy free-text `Depends on:` line (#4028). It is shared by the create and
// preview responses and mirrors docs/api/v0.openapi.yaml's
// CampaignDependencyWarning schema. It is INFORMATIONAL: the edge is still
// honoured, and neither verb refuses on it.
type campaignDependencyWarning struct {
	// IssueRef is the item relying on the legacy line, as issue:N.
	IssueRef string `json:"issue_ref"`
	// Code is always legacy_text_dependency.
	Code string `json:"code"`
	// Targets are the item's legacy_text dependency targets, rendered through
	// the same authority every other edge rendering uses (TargetRef for a
	// depends_on edge, issue:N for a satisfied one), sorted and deduped.
	Targets []string `json:"targets"`
	// Message names the issue, the targets and the remedy.
	Message string `json:"message"`
}

// legacyDependencyWarnings builds one warning per item that relies on a
// legacy_text depends_on edge (#4028), walking EVERY edge class the provider
// returned — in-set Edges, DroppedEdges and SatisfiedEdges — so a legacy line
// whose edge dangles or was elided as satisfied is warned about too. Warnings
// are sorted by issue number; targets are sorted and deduped. A native edge
// never warns. Returns nil when no edge is legacy_text, so both responses omit
// the key.
func legacyDependencyWarnings(res *workmgmt.EpicChildrenResult) []campaignDependencyWarning {
	if res == nil {
		return nil
	}
	targetsOf := map[int]map[string]struct{}{}
	add := func(from int, target string) {
		if targetsOf[from] == nil {
			targetsOf[from] = map[string]struct{}{}
		}
		targetsOf[from][target] = struct{}{}
	}
	for _, edges := range [][]workmgmt.DependsEdge{res.Edges, res.DroppedEdges} {
		for _, e := range edges {
			if e.Source == workmgmt.DependencySourceLegacyText {
				add(e.From, e.TargetRef())
			}
		}
	}
	for _, e := range res.SatisfiedEdges {
		if e.Source == workmgmt.DependencySourceLegacyText {
			add(e.From, "issue:"+strconv.Itoa(e.To))
		}
	}
	if len(targetsOf) == 0 {
		return nil
	}
	froms := make([]int, 0, len(targetsOf))
	for from := range targetsOf {
		froms = append(froms, from)
	}
	sort.Ints(froms)
	out := make([]campaignDependencyWarning, 0, len(froms))
	for _, from := range froms {
		targets := make([]string, 0, len(targetsOf[from]))
		for t := range targetsOf[from] {
			targets = append(targets, t)
		}
		sort.Strings(targets)
		out = append(out, campaignDependencyWarning{
			IssueRef: "issue:" + strconv.Itoa(from),
			Code:     legacyTextDependencyWarningCode,
			Targets:  targets,
			Message: "issue #" + strconv.Itoa(from) + " depends on " + strings.Join(targets, ", ") +
				` only through a legacy free-text "Depends on:" line; add a native "blocked by" link for each so the dependency survives once legacy parsing is retired (the line is still honoured until then)`,
		})
	}
	return out
}

// campaignItemResponse mirrors docs/api/v0.openapi.yaml's `CampaignItem`
// schema. run_id is omitempty (a *uuid.UUID) so an unlinked item — the
// pre-dispatch default — carries no run_id key rather than a null.
type campaignItemResponse struct {
	ID        uuid.UUID  `json:"id"`
	IssueRef  string     `json:"issue_ref"`
	DependsOn []string   `json:"depends_on"`
	RunID     *uuid.UUID `json:"run_id,omitempty"`
	State     string     `json:"state"`
	// PauseReason records why a paused item was handed off to a human (the
	// page event + run/stage/gate). Omitted (omitempty) unless the item is —
	// or was — paused; mirrors the domain *PauseReason.
	PauseReason *campaign.PauseReason `json:"pause_reason,omitempty"`
	// Position is the item's place in the campaign queue
	// (campaign_items.queue_position, migration 0074) — for a grooming-sourced
	// campaign, its ratified rank. Always present: it is the field that makes
	// the queue order legible without inferring it from the array index. It is
	// 0-based and dense for ordinary items, but an EXPEDITED item (#4234) takes
	// min(existing)-1 to head the queue, so it may be NEGATIVE and the dense
	// 0-based invariant no longer holds once a campaign has one.
	Position int `json:"position"`
	// ResolvedBy is the durable provenance of HOW the item reached its terminal
	// state (campaign_items.resolved_by, migration 0085 / #3563). The only
	// non-empty value today is "issue_closed": the reconcile-on-read
	// issue-closed pass settled it off the forge's issue state. omitempty, so
	// an item with no recorded provenance — every pre-0085 row, every
	// operator/run-driven outcome — keeps its exact pre-#3563 wire shape.
	ResolvedBy string `json:"resolved_by,omitempty"`
	// Expedited, ExpediteKind, Workflow and ExpediteReason tag an EXPEDITED
	// item — one the campaign hotfix verb added (#4234) — with its kind, the
	// workflow it runs under and the operator's reason. All omitempty, so an
	// ordinary item keeps its exact wire shape. ExpediteReason is
	// untrusted-origin text, rendered only as data.
	Expedited      bool      `json:"expedited,omitempty"`
	ExpediteKind   string    `json:"expedite_kind,omitempty"`
	Workflow       string    `json:"workflow,omitempty"`
	ExpediteReason string    `json:"expedite_reason,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	// Awaiting is what a running item with a non-terminal linked run waits on
	// (E88.4 / #4528, campaign_item_awaiting.go). Set ONLY by the status read;
	// omitempty, so the items-list route and unstarted, terminal and
	// run-terminal items keep their exact wire shape.
	Awaiting *campaignItemAwaitingPayload `json:"awaiting,omitempty"`
}

// campaignRollupPayload is the engine's readiness partition over a
// campaign's items (campaign.Eligibility, engine.go). Every slice holds
// issue refs; an item appears in exactly one slice. Mirrors
// docs/api/v0.openapi.yaml's `CampaignRollup` schema. Slices are
// normalized to non-nil so the wire shape is always a JSON array.
type campaignRollupPayload struct {
	Eligible []string `json:"eligible"`
	// HumanLed holds deps-satisfied items carrying autonomy:low — human-led work
	// diverted out of Eligible so the auto-driver never dispatches it. Like the
	// other slices it is always an array (never null).
	HumanLed  []string `json:"human_led"`
	Blocked   []string `json:"blocked"`
	Running   []string `json:"running"`
	Done      []string `json:"done"`
	Failed    []string `json:"failed"`
	Cancelled []string `json:"cancelled"`
	// Paused holds items the auto-driver handed off to a human (E25.7). Like
	// the other slices it is always an array (never null).
	Paused []string `json:"paused"`
	// Replanning holds items whose run an approver rejected at the plan gate
	// (#5379): non-terminal, awaiting the operator's restart verb, and never
	// folded into failed or cancelled. Always an array (never null).
	Replanning []string `json:"replanning"`
}

// campaignNextActionPayload tells the operator-agent what to do next with
// a campaign, distilled from the rollup partition by
// computeCampaignNextAction. Mirrors runNextActionPayload (runs.go): kept
// distinct from any domain type so the API surface is explicit.
type campaignNextActionPayload struct {
	Action   string `json:"action"`
	IssueRef string `json:"issue_ref,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// createCampaignRequest is the POST /v0/campaigns body: the repo and EITHER an
// epic ref to decompose into the campaign DAG OR an explicit items issue list
// (the no-epic variant, E48.36 / #2051). repo is always required; at least one
// of epic_ref / items must be present.
type createCampaignRequest struct {
	Repo string `json:"repo"`
	// EpicRef is the epic to decompose into the campaign DAG. OPTIONAL as of
	// #2051: when it is absent AND items is present, the campaign is assembled
	// over exactly the named items (the no-epic variant) by resolving each
	// item's depends_on directly. An empty request (neither epic_ref nor items)
	// still fails closed with 400 validation_failed.
	EpicRef string `json:"epic_ref,omitempty"`
	// PausePolicy is the OPTIONAL pause behavior for a gate hand-off (E25.7):
	// "pause_campaign" (block the whole campaign, the default) or "pause_item"
	// (continue-others). Empty normalizes to pause_campaign inside
	// campaign.Persist, so omitting it yields the conservative default.
	PausePolicy string `json:"pause_policy,omitempty"`
	// OperatorAgent is the OPTIONAL campaign-level operator_agent override
	// (E25.12 / #1451): a delegation block that tightens or relaxes the
	// per-workflow contract for ALL the campaign's issue-runs, winning
	// wholesale over the gate/workflow blocks. Carried as raw JSON and
	// validated against spec.OperatorAgent (unknown fields rejected) in the
	// handler before it is stored opaquely. Omit it for no override (each
	// issue-run inherits its workflow's contract — the unchanged default).
	OperatorAgent json.RawMessage `json:"operator_agent,omitempty"`
	// Items is the OPTIONAL subset filter (#2003) / no-epic item list (#2051):
	// issue refs (N, #N or issue:N, #3314). WITH epic_ref it is a subset filter —
	// every ref must be a child of epic_ref (a non-child fails
	// campaign_item_not_child, 422) and the DAG is built over just these
	// children. WITHOUT epic_ref it is the AUTHORITATIVE set — the campaign
	// assembles over exactly these issues, resolving each one's depends_on
	// directly (the no-epic variant). In BOTH modes an included item whose
	// depends_on targets an issue OUTSIDE the set fails
	// campaign_dangling_dependency, exactly as a cross-epic dangling edge does.
	// Empty/omitted WITH epic_ref sweeps every child — the backward-compatible
	// default; empty/omitted WITHOUT epic_ref fails 400 validation_failed.
	Items []string `json:"items,omitempty"`
	// WorkingDir is the OPTIONAL campaign-level checkout binding (E48.87 /
	// #2527): bound ONCE here, every item run minted from this campaign
	// inherits it when POST /v0/campaigns/{id}/runs passes no per-item
	// working_dir. When non-empty it must be ABSOLUTE (400 validation_failed
	// otherwise) — a relative binding would resolve against the daemon host's
	// cwd and poison every run that inherited it. Omit for no binding: each
	// item run then needs #2498's explicit per-item value (a local one is
	// refused working_dir_required without either).
	WorkingDir string `json:"working_dir,omitempty"`
	// RunnerKind is the OPTIONAL campaign-level runner kind (#4485): recorded
	// ONCE here, every item run minted from this campaign inherits it when POST
	// /v0/campaigns/{id}/runs passes no per-item runner_kind. When non-empty it
	// must be one of run.ValidRunnerKinds (400 validation_failed otherwise).
	// Omit it to record none: each item run then resolves through the rest of
	// the ladder — 'local' when the campaign binds working_dir, else the
	// github_actions default. Bind 'local' together with working_dir for a
	// local campaign.
	RunnerKind string `json:"runner_kind,omitempty"`
	// GroomingSource is the OPTIONAL THIRD campaign source (E54.6 / #2238): an
	// approved grooming run whose ratified priority order becomes this
	// campaign's queue. Its PRESENCE selects the source and it is MUTUALLY
	// EXCLUSIVE with both epic_ref and items — silent precedence among three
	// sources is how an operator gets a batch they did not ask for, so the
	// combination is a 400 rather than a precedence rule.
	GroomingSource *groomingSourceRequest `json:"grooming_source,omitempty"`
	// Provider is the OPTIONAL work-item provider id (E69.x / #3645) that
	// overrides the conventions-resolved provider for THIS call:
	// "github_projects" | "gitlab" | "jira", validated against the LIVE
	// registry (workmgmt.Registered) with the other body checks so a bad value
	// costs no forge round-trip. Empty/omitted is a no-op that falls through to
	// the conventions-resolved provider — the backward-compatible default.
	//
	// WHY IT IS A WORK-ITEM PROVIDER ID AND NOT THE `forge` ENUM POST /v0/runs
	// CARRIES. The thing being selected is Conventions.Provider, whose
	// registered id space includes `jira` — an id no two-member github|gitlab
	// enum can name. And `forge` on a run means something different: which
	// forge HOSTS the repo and stamps the installation_ref. Reusing that name
	// would be actively wrong on a deployment whose repo is on GitHub while its
	// work items live in Jira.
	Provider string `json:"provider,omitempty"`
}

// workItemProviderFor / registeredWorkItemProvidersFn are the capability seams
// over the process-GLOBAL work-item provider registry, mirroring
// product_report.go's feedbackProviderFor / registeredFeedbackProvidersFn
// idiom (#3628) and conventionsLoader.
//
// They exist because workmgmt.Register has NO Unregister: a test that needs the
// zero-registered arm (the m1 refusal mode below) or a deterministic registered
// SET cannot get there by un-doing a sibling test's registration, and a
// process-global registry makes such a test order-dependent. Routing both the
// LOOKUP and the REGISTERED-SET read through vars lets a test present either
// registry state deterministically without mutating the global.
//
// Production leaves both at the real registry functions, so no wiring changes.
var (
	workItemProviderFor           = workmgmt.Get
	registeredWorkItemProvidersFn = workmgmt.Registered
)

// resolveCampaignProviderID is the campaign path's work-item provider ladder:
// a non-empty request-level `provider` WINS, else the conventions-resolved
// conv.Provider (which itself defaults to github_projects via
// workmgmt.Default() when the repo carries no .fishhawk/work-management.yaml
// and the deployment sets no override).
//
// It is a PURE function (no ResponseWriter) so the registry validation in the
// handler's body-check block and the refusal shaping at the Get call site stay
// separately testable. The ladder is deliberately TWO rungs, unlike
// resolveCreateForge's three: there is no accounts-registry rung for a
// work-item provider — the accounts `provider` discriminator selects the
// conventions FETCH forge, not the tracker.
func resolveCampaignProviderID(req *createCampaignRequest, conv workmgmt.Conventions) string {
	if p := strings.TrimSpace(req.Provider); p != "" {
		return p
	}
	return conv.Provider
}

func toCampaignResponse(c *campaign.Campaign) campaignResponse {
	return campaignResponse{
		ID:          c.ID,
		Repo:        c.Repo,
		EpicRef:     c.EpicRef,
		State:       string(c.State),
		PausePolicy: string(c.PausePolicy),
		// Raw JSON passthrough: nil bytes → omitted (omitempty), so a campaign
		// with no override carries no operator_agent key.
		OperatorAgent: json.RawMessage(c.OperatorAgent),
		// The campaign-level checkout binding (E48.87 / #2527). Empty → omitted,
		// so an unbound campaign carries no working_dir key.
		WorkingDir: c.WorkingDir,
		// The campaign-level runner kind (#4485). Empty → omitted, so a campaign
		// with no recorded kind carries no runner_kind key.
		RunnerKind: c.RunnerKind,
		// Durable grooming provenance, raw JSON passthrough (E54.6 / #2238):
		// nil bytes → omitted. Read from the COLUMN, so a campaign names its
		// source order for as long as the row exists — the create response is a
		// convenience, not the system of record.
		GroomingSource: json.RawMessage(c.GroomingSource),
		CreatedAt:      c.CreatedAt,
		UpdatedAt:      c.UpdatedAt,
	}
}

func toCampaignItemResponse(it *campaign.Item) campaignItemResponse {
	deps := it.DependsOn
	if deps == nil {
		deps = []string{}
	}
	out := campaignItemResponse{
		ID:          it.ID,
		IssueRef:    it.IssueRef,
		DependsOn:   deps,
		RunID:       it.RunID,
		State:       string(it.State),
		PauseReason: it.PauseReason,
		Position:    it.Position,
		ResolvedBy:  it.ResolvedBy,
		CreatedAt:   it.CreatedAt,
		UpdatedAt:   it.UpdatedAt,
	}
	if e := it.Expedite; e != nil {
		out.Expedited = true
		out.ExpediteKind = e.Kind
		out.Workflow = e.Workflow
		out.ExpediteReason = e.Reason
	}
	return out
}

// toCampaignRollupPayload maps a campaign.Eligibility partition onto the
// wire payload, normalizing every nil slice to an empty slice so the JSON
// shape is a stable array (never null) for each partition.
//
// The engine's Restartable partition (deps-satisfied, non-human-led cancelled
// or failed items restartable via the operator verb, #1729/#1838) has NO
// dedicated wire slice: each restartable item rides the slice of its OWN state
// (#5267). A restartable failed item (Eligibility.RestartableFailed) goes in
// `failed`, and a restartable cancelled item goes in `cancelled`, so a failed
// item is never shown as cancelled. The CampaignRollup wire contract (OpenAPI
// + the fishhawk-mcp client struct) is unchanged; the restart signal reaches
// the operator through next_action (start_run), not a new slice.
func toCampaignRollupPayload(e campaign.Eligibility) campaignRollupPayload {
	nz := func(s []string) []string {
		if s == nil {
			return []string{}
		}
		return s
	}
	// Bucket each Restartable ref by its own state, preserving Restartable's
	// order within each slice (#5267).
	failed := make([]string, 0, len(e.Failed)+len(e.RestartableFailed))
	failed = append(failed, e.Failed...)
	failed = append(failed, e.RestartableFailed...)
	cancelled := make([]string, 0, len(e.Cancelled)+len(e.Restartable))
	cancelled = append(cancelled, e.Cancelled...)
	for _, ref := range e.Restartable {
		if !containsRef(e.RestartableFailed, ref) {
			cancelled = append(cancelled, ref)
		}
	}
	return campaignRollupPayload{
		Eligible:  nz(e.Eligible),
		HumanLed:  nz(e.HumanLed),
		Blocked:   nz(e.Blocked),
		Running:   nz(e.Running),
		Done:      nz(e.Done),
		Failed:    failed,
		Cancelled: cancelled,
		Paused:    nz(e.Paused),
		// Replanning (#5379) is its own slice — a rejected plan is neither a
		// failure nor a cancellation, so it is never folded into either.
		Replanning: nz(e.Replanning),
	}
}

// computeCampaignNextAction distills the rollup partition into the single
// next step for the operator-agent. PRECEDENCE is FORWARD-PROGRESS-first and
// STRICT, in this order (#1838 reordered this so a failed item no longer
// suppresses sibling dispatch):
//
//  1. any paused item -> "resume" on the first paused ref. The auto-driver
//     handed a gate off to a human (E25.7); the campaign is stalled until the
//     gate is handled and the operator resumes it. Ranked first so a paused
//     hand-off is surfaced before new dispatch.
//  2. else any eligible (autonomous) item -> "start_run" on the first eligible
//     ref. start_run WINS over attend_human_led AND over a stuck failed item:
//     whenever ANY autonomous item is dispatchable it is surfaced first, so a
//     failed or human-led item never stalls DAG-independent autonomous work
//     (#1838: a quarantined failed item leaves its eligible siblings dispatchable).
//  3. else any replanning item -> "start_run" on the first replanning ref
//     (#5379). An approver rejected the item's plan; its run_id still names the
//     rejected run, and fishhawk_start_campaign_item_run mints a fresh run whose
//     plan prompt carries the rejection as prior-rejection feedback. Ranked
//     BELOW Eligible (a rejected item never pre-empts fresh DAG-independent
//     work — the same reason the driver does not auto-dispatch it) and directly
//     above Restartable, so it fires only when no item is paused or eligible.
//  4. else any restartable (cancelled OR failed, deps-satisfied, non-human-led)
//     item -> "start_run" on the first restartable ref. A cancelled (#1729) or
//     failed (#1838) item with a satisfied DAG position has a forward path via
//     the operator restart verb: surfaced as start_run so dependents no longer
//     stay blocked forever. Ranked below Eligible (a fresh unstarted item is
//     preferred over a restart) and above HumanLed.
//  5. else any human-led item -> "attend_human_led" on the first human-led ref.
//     Fires ONLY when len(Eligible)==0 && len(Replanning)==0 &&
//     len(Restartable)==0 && len(HumanLed)>0
//     — every deps-satisfied item that remains is autonomy:low, reserved for
//     human leadership, so the operator (not an auto-driver) must pick it up.
//  6. else any failed item -> "attention" on the first failed ref. Only a
//     GENUINELY-STUCK failed item reaches here — deps-unsatisfied or human-led,
//     so NextEligible left it in Failed rather than diverting it to Restartable
//     (#1838). It cannot be auto-restarted (no satisfied forward path), so the
//     operator must resolve its run manually. Ranked below the dispatch arms so a
//     stuck failure never suppresses still-actionable sibling work.
//  7. else any running or blocked item -> "wait".
//  8. else (every item terminal done/cancelled) -> "complete".
//
// TERMINAL POST-FILTER (#2681). The eight arms above read ONLY the item
// partition, so a campaign that has itself gone TERMINAL could still advertise
// a verb the campaign-state gate refuses — the wedge this filter closes. When
// state.IsTerminal() the base action is rewritten:
//
//   - start_run on a Restartable item under a FAILED campaign is KEPT (with a
//     reopen-flavoured detail): handleStartCampaignItemRun now admits a
//     terminal-failed campaign and reopens it atomically, so this verb is
//     genuinely legal. start_run on a Replanning item is NOT kept (#5379): the
//     reopen admits only a restartable item, so it falls to `closed`;
//   - complete is KEPT: a terminal campaign whose every item is done advertises
//     no verb at all, so it is already truthful;
//   - everything else becomes the `closed` action, which advertises no campaign
//     verb and points the operator at driving the leftover issue standalone.
//
// A NON-terminal campaign is byte-identical to the pre-#2681 behavior. That
// INCLUDES the derived `awaiting_human` state (E72.33 / #3660): it is
// deliberately non-terminal, so this filter never fires for it and such a
// campaign keeps reporting the truthful `attend_human_led` rather than `closed` —
// one of the three reasons a terminal `succeeded` was rejected for that case. In
// particular a PAUSED campaign is not terminal, so it still advertises `resume`
// — and that is correct, not an omission: resume is legal on a paused campaign
// (POST /resume accepts it), so the "never advertise a refused verb" invariant
// already holds there. Reporting `closed` for a paused campaign would be the
// actual defect: it would tell the operator to abandon a campaign that is one
// verb away from continuing.
func computeCampaignNextAction(state campaign.State, e campaign.Eligibility) campaignNextActionPayload {
	base := baseCampaignNextAction(e)
	if !state.IsTerminal() {
		return base
	}
	switch {
	case base.Action == "start_run" && state == campaign.StateFailed && containsRef(e.Restartable, base.IssueRef):
		// The one verb that IS legal against a terminal campaign: the operator
		// restart, which reopens the failed campaign and resets the item in one
		// atomic repository call (campaign.Repository.ReopenCampaignForItemRestart).
		base.Detail = "this item failed but its dependencies are satisfied; fishhawk_start_campaign_item_run REOPENS the terminal-failed campaign (flipping it back to running) and resets the item in one atomic step, then mints a fresh run"
		return base
	case base.Action == "complete":
		// Every item terminal-and-done: no verb is advertised, so nothing to fix.
		return base
	default:
		// Counts mirror the WIRE rollup the operator reads: toCampaignRollupPayload
		// buckets each Restartable item by its own state (#5267), so a restartable
		// failed item counts as failed and a restartable cancelled one as cancelled.
		failed := len(e.Failed) + len(e.RestartableFailed)
		cancelled := len(e.Cancelled) + len(e.Restartable) - len(e.RestartableFailed)
		counts := fmt.Sprintf("%d succeeded, %d failed, %d cancelled", len(e.Done), failed, cancelled)
		if len(e.Replanning) > 0 {
			// Replanning is its own wire slice (#5379); count it only when present
			// so the pre-#5379 detail stays byte-identical.
			counts += fmt.Sprintf(", %d replanning", len(e.Replanning))
		}
		return campaignNextActionPayload{
			Action: "closed",
			// Carry the ref the base arm named (when it named one) so the operator
			// still has the stranded issue to drive standalone.
			IssueRef: base.IssueRef,
			Detail: fmt.Sprintf(
				"the campaign is %s and can start no further item runs (%s); drive any remaining issue standalone with fishhawk_start_run — the campaign will not track its outcome",
				state, counts),
		}
	}
}

// baseCampaignNextAction is the item-partition-only computation: the eight-arm
// precedence documented on computeCampaignNextAction (#1838; the replanning arm
// is #5379). It
// is split out so the terminal post-filter reads as a filter over a stable base
// rather than as seven more interleaved conditions.
func baseCampaignNextAction(e campaign.Eligibility) campaignNextActionPayload {
	switch {
	case len(e.Paused) > 0:
		return campaignNextActionPayload{
			Action:   "resume",
			IssueRef: e.Paused[0],
			Detail:   "the auto-driver paged a human at a run gate; handle the gate then POST /resume to continue the campaign",
		}
	case len(e.Eligible) > 0:
		return campaignNextActionPayload{
			Action:   "start_run",
			IssueRef: e.Eligible[0],
			Detail:   "this item's dependencies are satisfied and it has no run yet",
		}
	case len(e.Replanning) > 0:
		return campaignNextActionPayload{
			Action:   "start_run",
			IssueRef: e.Replanning[0],
			Detail:   replanningDetail,
		}
	case len(e.Restartable) > 0:
		return campaignNextActionPayload{
			Action:   "start_run",
			IssueRef: e.Restartable[0],
			Detail:   "this item was cancelled or failed but its dependencies are satisfied; restart it via fishhawk_start_campaign_item_run to unblock its dependents",
		}
	case len(e.HumanLed) > 0:
		return campaignNextActionPayload{
			Action:   "attend_human_led",
			IssueRef: e.HumanLed[0],
			Detail:   attendHumanLedDetail(e.HumanLed),
		}
	case len(e.Failed) > 0:
		return campaignNextActionPayload{
			Action:   "attention",
			IssueRef: e.Failed[0],
			Detail:   "a campaign item failed and cannot be auto-restarted (its dependencies are unsatisfied or it is human-led); resolve its run manually before the campaign can proceed",
		}
	case len(e.Running) > 0 || len(e.Blocked) > 0:
		return campaignNextActionPayload{
			Action: "wait",
			Detail: "items are running or blocked on a dependency; nothing to dispatch yet",
		}
	default:
		return campaignNextActionPayload{
			Action: "complete",
			Detail: "every campaign item reached a terminal state",
		}
	}
}

// replanningDetail is the start_run detail for a replanning item (#5379).
const replanningDetail = "an approver rejected this item's plan, so it is replanning (not failed); its run_id names the rejected run. fishhawk_start_campaign_item_run mints a fresh run whose plan prompt carries the rejection reason as prior-rejection feedback"

// humanLedRefsInDetail bounds how many human-led refs the attend_human_led
// detail enumerates, so a large campaign's detail stays readable. Refs past the
// cap are summarized as a "(+N more)" tail rather than dropped silently.
const humanLedRefsInDetail = 10

// attendHumanLedDetail renders the attend_human_led detail. It keeps the pre-#3660
// guidance sentence BYTE-IDENTICAL as its prefix — every existing reader and
// assertion sees the same wording — and appends the COUNT of remaining human-led
// items plus their refs, so an operator learns how much human work is owed rather
// than only the first item (E72.33 / #3660). Callers pass a non-empty slice (the
// arm is guarded on len(e.HumanLed) > 0).
func attendHumanLedDetail(humanLed []string) string {
	const guidance = "this item's dependencies are satisfied but it is autonomy:low (human-led); a human must lead it — do not dispatch an agent run"
	shown := humanLed
	tail := ""
	if len(shown) > humanLedRefsInDetail {
		shown = shown[:humanLedRefsInDetail]
		tail = fmt.Sprintf(" (+%d more)", len(humanLed)-humanLedRefsInDetail)
	}
	noun := "items remain"
	if len(humanLed) == 1 {
		noun = "item remains"
	}
	return fmt.Sprintf("%s. %d human-led %s: %s%s",
		guidance, len(humanLed), noun, strings.Join(shown, ", "), tail)
}

// handleCreateCampaign implements POST /v0/campaigns. It assembles a
// campaign from an epic ref — querying the epic's children + depends_on
// edges via the workmgmt provider, wave-ordering them with
// campaign.Assemble, and persisting the result with campaign.Persist — and
// returns the created campaign.
//
// This is a RUNLESS create: there is no run row, so it resolves the repo's
// GitHub App installation directly via s.cfg.GitHub.GetRepoInstallation
// (the same path POST /v0/runs uses at runs.go:498), which the real GitHub
// provider needs to mint an installation token for the children query.
//
// Idempotency-Key (E25.13 / #1455) is honoured, mirroring POST /v0/runs
// (runs.go): when the header is set, a previously-created campaign with the
// same (repo, key) is returned 200 with idempotent:true instead of minting a
// duplicate at 201. An empty header is equivalent to "not idempotent" — every
// call mints a new campaign.
func (s *Server) handleCreateCampaign(w http.ResponseWriter, r *http.Request) {
	// requestStart anchors the no-epic issue-set resolution deadline (#3113).
	//
	// WHY HANDLER ENTRY AND NOT THE RESOLVER CALL (operator condition 1(b)):
	// the MCP client's timeout measures the ENTIRE request, so a budget that
	// started only at the resolver call would leave everything before it —
	// auth, body decode, the idempotency lookup, body validation, provider
	// resolution, the (now provider-gated) installation lookup, grooming-order
	// resolution — outside the measured span and unbounded. The
	// client could then still abort first, which is exactly this issue's
	// defect. Anchoring at handler entry folds that pre-resolution work into
	// the bounded span, which is where the unbounded per-item forge cost the
	// budget exists for actually lives.
	//
	// WHAT STILL SITS OUTSIDE THE SERVER-BOUNDED SPAN (and is therefore NOT a
	// "same span" guarantee — the honest framing after the #3113 fix-up). The
	// resolveCtx below is cancelled the instant ResolveDependencies returns, so
	// the server bounds ONLY [handler entry .. resolver return]. The client's
	// 11-minute wall, by contrast, measures from before network transit to
	// after the full response is read. Three pieces of the client's span are
	// therefore OUTSIDE the server's budget:
	//   (a) network transit in both directions;
	//   (b) the middleware chain ahead of this handler (request-id, bearer
	//       authentication — requireWriteScope reads an Identity the auth
	//       middleware already resolved, so the token lookup runs before
	//       requestStart);
	//   (c) all POST-resolution handler work — the advisory admission screen
	//       (#3649), campaign row + item row persistence, the idempotency
	//       record, and response encoding + write.
	// The one-minute margin (issueSetClientTimeout 11m − MaxIssueSetResolution-
	// Budget 10m) must absorb (a)+(b)+(c). It is adequate for (c) because that
	// work is local database writes on an already-open pool, a small JSON
	// encode, and ONE workflow-spec file fetch for the admission screen — NOT
	// per-item forge round-trips — so it does not scale with issue count, the
	// dimension #3113 is about. That single fetch is the one non-local piece of
	// (c); if the margin ever proves tight it is the first thing to move behind
	// the resolution deadline. THIS IS AN ARGUED MARGIN, NOT A
	// CONSTRUCTED GUARANTEE: no server-side deadline can bound client-side
	// transit, and (c) is bounded by inspection rather than by a deadline.
	//
	// DO NOT "FIX" THIS BY WRAPPING THE WHOLE HANDLER IN A DEADLINE. Aborting
	// after a resolution that already SUCCEEDED would throw away up to ten
	// minutes of completed forge reads only to report a timeout for work that
	// finished — strictly worse than letting the persistence + write run to
	// completion. The deadline belongs on the resolver, which is where it is.
	requestStart := time.Now()
	if !s.requireWriteScope(w, r, "write:campaigns") {
		return
	}
	// A run-bound (mcp:run:*) subject may not create a campaign (#5266 U2):
	// refused right after the scope gate and BEFORE the body decode, the
	// idempotency lookup, any forge read (the issue-set resolution and the
	// admission screen's spec fetch), Persist and create-open — the
	// campaign_hotfix.go precedent. Unconditional, not only on a driver-run
	// deployment: a run-bound create was never a supported operator path (the
	// runner egress proxy already denies the route), and a deployment's driver
	// posture can change at restart while its campaigns persist.
	if _, runBound := runBoundTokenRunID(IdentityFrom(r.Context())); runBound {
		s.writeError(w, r, http.StatusForbidden, "run_token_forbidden",
			"a run-bound agent token may not create a campaign; on a deployment that runs the campaign driver a created campaign opens running and its eligible items start without a further operator verb, so creation is an operator action", nil)
		return
	}
	if s.cfg.CampaignRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "campaign_repo_unconfigured",
			"campaigns endpoint requires a configured campaign repository", nil)
		return
	}

	var req createCampaignRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body is not valid JSON or contains unknown fields",
			map[string]any{"error": err.Error()})
		return
	}

	// Idempotency-Key (E25.13 / #1455). When set, a previously-created campaign
	// with the same (repo, key) is returned 200 + idempotent:true instead of
	// minting + dispatching a duplicate. Empty header is equivalent to "not
	// idempotent" — every call mints a new campaign. The three-branch shape
	// (hit / ErrNotFound / other error) mirrors runs.go.
	//
	// RESOLVED FIRST, ahead of BODY VALIDATION as well as the provider and
	// forge work (operator condition 2, #3645). A replay is a read of an
	// already-committed decision: re-validating the body would let a
	// deployment-state change AFTER the original create — an unregistered
	// explicit `provider`, a retired pause_policy — turn a replay of a campaign
	// that already exists into a 400, which is the opposite of what an
	// idempotency key is for. This is an ERROR-PRECEDENCE change for a replay
	// carrying an invalid body; see backend/internal/server/README.md.
	idempKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idempKey != "" {
		existing, err := s.cfg.CampaignRepo.GetCampaignByIdempotencyKey(r.Context(), req.Repo, idempKey)
		switch {
		case err == nil:
			// Replay: return the prior campaign with 200 + idempotent:true.
			resp := toCampaignResponse(existing)
			resp.Idempotent = true
			s.writeJSON(w, r, http.StatusOK, resp)
			return
		case errors.Is(err, campaign.ErrNotFound):
			// First call with this key — fall through to create.
		default:
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"idempotency lookup failed", map[string]any{"error": err.Error()})
			return
		}
	}

	epicRef, owner, name, refusal := validateCampaignSourceShape(req)
	if refusal != nil {
		s.writeCampaignSourceRefusal(w, r, refusal)
		return
	}
	// pause_policy is optional; an empty value normalizes to pause_campaign in
	// campaign.Persist. A non-empty value must be a recognized policy, caught
	// here so a typo surfaces a 400 rather than a DB CHECK violation at insert.
	if req.PausePolicy != "" && !validPausePolicies[req.PausePolicy] {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"pause_policy must be one of pause_campaign, pause_item",
			map[string]any{"field": "pause_policy", "got": req.PausePolicy})
		return
	}
	// operator_agent is OPTIONAL. When present, it must be a well-formed
	// spec.OperatorAgent block (unknown fields rejected) — validated HERE so a
	// malformed override surfaces a 400 at create rather than being stored
	// opaquely and failing later at the auto-driver consumer (slice B). The
	// validated raw bytes are stored verbatim; the campaign package stays
	// spec-free. A JSON `null` (or omission) is treated as "no override".
	operatorAgentBytes, ok := validateOperatorAgent(req.OperatorAgent)
	if !ok {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"operator_agent must be a valid operator-agent block",
			map[string]any{"field": "operator_agent"})
		return
	}
	// working_dir is the OPTIONAL campaign-level checkout binding (E48.87 /
	// #2527). When non-empty it must be ABSOLUTE — the same guard
	// handleStartCampaignItemRun and handleCreateRun apply to their per-run
	// bindings, applied here because a relative binding stored on the campaign
	// would be inherited by every item run and resolve against the daemon host's
	// cwd rather than the operator's project (the #1866 contamination shape,
	// multiplied across the batch). Validated HERE — with the other body checks,
	// BEFORE the Idempotency-Key lookup and the installation resolution — so a
	// bad value costs no forge round-trip and the refusal is reachable without a
	// live forge.
	if req.WorkingDir != "" && !filepath.IsAbs(req.WorkingDir) {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"working_dir must be an absolute path",
			map[string]any{"field": "working_dir", "got": req.WorkingDir})
		return
	}
	// runner_kind is the OPTIONAL campaign-level runner kind (#4485). When
	// non-empty it must be a known runner kind — a bogus value stored on the
	// campaign would be inherited by every item run. Validated HERE, with the
	// other body checks and BEFORE the provider selector, so a typo costs no
	// forge round-trip and persists no campaign.
	if _, ok := run.ValidRunnerKinds[req.RunnerKind]; req.RunnerKind != "" && !ok {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			validRunnerKindsMessage,
			map[string]any{"field": "runner_kind", "got": req.RunnerKind})
		return
	}
	// provider is the OPTIONAL work-item provider selector (#3645), validated
	// here — with the other body checks and BEFORE the conventions load, the
	// provider dispatch and the installation lookup — so a typo costs no forge
	// round-trip. SHARED with POST /v0/campaigns/preview (#3647) so both answer
	// the identical refusal.
	if provRefusal := validateCampaignProviderSelector(req); provRefusal != nil {
		s.writeCampaignSourceRefusal(w, r, provRefusal)
		return
	}

	// Resolve the item set to assemble over through the SHARED source resolver
	// (#3647): provider resolution, the provider-gated installation lookup, the
	// grooming order, the epic-sweep-or-issue-set branch and the ratified-rank
	// permutation. POST /v0/campaigns/preview calls the SAME helper, which is
	// what makes "the preview is what create would do" structural rather than
	// argued.
	source, refusal := s.resolveCampaignSource(r.Context(), requestStart, req, epicRef, owner, name)
	if refusal != nil {
		s.writeCampaignSourceRefusal(w, r, refusal)
		return
	}
	result := source.Result
	groomingOrder := source.Order
	groomingProvenance := source.Provenance
	groomingGuard := source.Guard

	// Assemble the wave-ordered DAG, failing closed on a dangling dependency
	// (a depends_on target outside the assembled set) or a dependency cycle. The
	// no-epic branch assembles with an empty EpicRef, persisting a no-epic
	// campaign (campaigns.epic_ref is TEXT NOT NULL with no CHECK, so "" is valid
	// and denotes the items-only variant). Assemble on the TRIMMED epicRef, not
	// raw req.EpicRef: a whitespace-only epic_ref routes to the no-epic branch
	// above (epicRef == "") but must PERSIST the empty-string no-epic sentinel,
	// not "   " — a future surface parsing Campaign.EpicRef expects "" for the
	// items-only variant (README: empty-string EpicRef). For a well-formed epic
	// ref TrimSpace is a no-op, so the epic path stays byte-identical.
	assembly, err := campaign.Assemble(epicRef, result)
	if err != nil {
		switch {
		case errors.Is(err, campaign.ErrDanglingDependency):
			// Enrich the details with the categorized edge lists so the MCP tool
			// can name the real cause+remedy per cause without string-parsing the
			// message (#2120). A defensively-wrapped dangling error (no typed
			// form) still maps to the 422 with just epic_ref.
			s.writeError(w, r, http.StatusUnprocessableEntity, "campaign_dangling_dependency",
				err.Error(), groomingDanglingDetails(DanglingDependencyDetails(err, req.EpicRef), groomingOrder))
			return
		case errors.Is(err, campaign.ErrCycle):
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				err.Error(), map[string]any{"epic_ref": req.EpicRef})
			return
		default:
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				err.Error(), map[string]any{"epic_ref": req.EpicRef})
			return
		}
	}

	// Run the ADVISORY admission screen (#3649) after Assemble succeeded — so
	// it never perturbs a refusal and costs nothing on a create that was going
	// to fail — and before Persist. It is fail-open on every branch and never
	// refuses, excludes or reorders: the result only rides the create response
	// and one best-effort audit row below.
	admissionScreen := s.screenCampaignAdmission(r.Context(), source.Scope,
		forge.RepoRef{Owner: owner, Name: name}, result.Children)

	// Thread the create request's pause_policy onto the assembly so it reaches
	// the persisted campaign (the call-site update deferred from slice 1; a
	// zero value is normalized to pause_campaign inside campaign.Persist).
	assembly.PausePolicy = campaign.PausePolicy(req.PausePolicy)
	// Thread the validated campaign-level operator_agent override onto the
	// assembly (E25.12). Nil = no override; the campaign inherits each
	// issue-run's workflow contract unchanged.
	assembly.OperatorAgent = operatorAgentBytes
	// Thread the validated campaign-level checkout binding onto the assembly so
	// it reaches the persisted campaign (E48.87 / #2527). Empty = no binding;
	// every item run then falls back to #2498's explicit per-item working_dir.
	assembly.WorkingDir = req.WorkingDir
	// Thread the validated campaign-level runner kind onto the assembly so it
	// reaches the persisted campaign (#4485). Empty = not recorded; every item
	// run then resolves it from the working_dir binding or the default.
	assembly.RunnerKind = req.RunnerKind
	// Thread the non-empty Idempotency-Key onto the assembly so it is stored on
	// the campaign (E25.13), making a later replay resolvable. Empty = nil = no
	// key (the unchanged default).
	if idempKey != "" {
		assembly.IdempotencyKey = &idempKey
	}

	// Thread the DURABLE grooming provenance onto the assembly so it rides the
	// campaign's OWN single-row INSERT (E54.6 / #2238). This is why a
	// grooming-sourced campaign can never exist unprovenanced: campaign.Persist
	// is not transactional and the audit emit below is best-effort, so a
	// provenance record written after the fact could be lost while the campaign
	// survived.
	if groomingProvenance != nil {
		raw, merr := json.Marshal(groomingProvenance)
		if merr != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"could not encode the grooming provenance", map[string]any{"error": merr.Error()})
			return
		}
		assembly.GroomingSource = raw
	}

	// Thread the grooming-currency guard onto the assembly so it rides the
	// campaign's OWN INSERT (E54.17 / #2817): the currency decision then commits
	// atomically with the row, closing the check-to-persist window between
	// resolveGroomingOrder's supersession scan above and this Persist. Nil for
	// every non-grooming source and for an allow_superseded grooming source
	// (resolveGroomingOrder returns a nil guard there deliberately).
	assembly.GroomingGuard = groomingGuard

	created, err := campaign.Persist(r.Context(), s.cfg.CampaignRepo, req.Repo, assembly)
	if err != nil {
		// The guarded INSERT declined: a strictly-newer approved grooming run
		// superseded the order between the scan and this atomic write, so no
		// campaign row exists. Mapped to the SAME 422 grooming_order_superseded the
		// pre-scan returns (with a best-effort superseded_by label), checked FIRST
		// so every other Persist failure keeps its existing 500 byte-for-byte.
		if errors.Is(err, campaign.ErrGroomingOrderSuperseded) && groomingGuard != nil {
			gse := s.groomingSupersededRefusal(r.Context(), groomingGuard)
			s.writeError(w, r, gse.Status, gse.Code, gse.Message, gse.Details)
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"persist campaign failed", map[string]any{"error": err.Error()})
		return
	}

	// Create-open (#5266): on a driver-run deployment the campaign opens
	// running in this request, so the driver starts its eligible items on its
	// next tick. A transition failure leaves it pending, truthfully.
	if s.campaignDriverRuns() {
		created = s.openCampaignForDriver(r.Context(), created)
	}

	// The audit entry is a SECOND copy of the provenance, for the chain. It is
	// best-effort, exactly like every other campaign audit emit — which is
	// precisely why it is not the system of record: the campaigns.grooming_source
	// column above is.
	if groomingProvenance != nil {
		s.emitCampaignAudit(r.Context(), auditCampaignGroomingSourceResolved, map[string]any{
			"campaign_id":     created.ID.String(),
			"repo":            created.Repo,
			"grooming_source": groomingProvenance,
		})
	}

	// Render the elided-because-already-satisfied depends_on edges into the
	// CREATE-response-only satisfied_dependencies block (#2953), and emit a
	// best-effort second copy as an audit entry so the elision is auditable
	// beyond the transient response. Empty = nothing was elided → no key, no audit.
	resp := toCampaignResponse(created)
	if elided := satisfiedDependencyPayloads(assembly.SatisfiedDependencies); len(elided) > 0 {
		resp.SatisfiedDependencies = elided
		s.emitCampaignAudit(r.Context(), auditCampaignDependencyElided, map[string]any{
			"campaign_id": created.ID.String(),
			"repo":        created.Repo,
			"elided":      elided,
		})
	}
	// The legacy-dependency warnings (#4028): create-response-only and
	// informational — the campaign was created regardless. Nil = no item relies
	// on a legacy `Depends on:` line → no key.
	resp.Warnings = legacyDependencyWarnings(result)
	// The admission screen block (#3649): rendered on the create response (the
	// preview carries it too, #5221), plus one best-effort audit copy that only
	// create writes. Nil = nothing found → no key, no audit. A findings-empty
	// block (the driver workflow is undefined in the spec, #5267) renders on
	// the response only: the audit stays a copy of at least one finding.
	if admissionScreen != nil {
		resp.AdmissionScreen = admissionScreen
	}
	if admissionScreen != nil && len(admissionScreen.Findings) > 0 {
		s.emitCampaignAudit(r.Context(), categoryCampaignAdmissionScreened, map[string]any{
			"campaign_id":              created.ID.String(),
			"repo":                     created.Repo,
			"findings":                 admissionScreen.Findings,
			"forbidden_paths_screened": admissionScreen.ForbiddenPathsScreened,
			"truncated":                admissionScreen.Truncated,
		})
	}

	s.writeJSON(w, r, http.StatusCreated, resp)
}

// satisfiedDependencyPayloads maps the assembly's elided edges onto the wire
// payload (#2953). Returns nil for an empty slice so the caller omits both the
// response key and the audit.
// campaignSourceRefusal is a typed, handler-independent refusal produced by the
// shared campaign source helpers (validateCampaignSourceShape /
// validateCampaignProviderSelector / resolveCampaignSource, #3647). It carries
// exactly the four arguments s.writeError takes, so a caller maps it to a
// response with no translation step — which is what lets POST /v0/campaigns and
// POST /v0/campaigns/preview answer BYTE-IDENTICAL refusals for the same cause.
// It composes groomingSourceError (same Status/Code/Message/Details shape)
// rather than replacing it.
type campaignSourceRefusal struct {
	Status  int
	Code    string
	Message string
	Details map[string]any
}

// campaignSourceResolution is the successful output of resolveCampaignSource:
// the resolved item set to assemble from, plus the grooming provenance the
// CREATE path threads onto the persisted campaign. The preview path reads
// Result (and renders Provenance); it never uses Guard, which only matters to a
// guarded INSERT.
type campaignSourceResolution struct {
	Result     *workmgmt.EpicChildrenResult
	Order      *campaign.GroomingOrder
	Provenance *campaignGroomingSourcePayload
	Guard      *campaign.GroomingCurrencyGuard
	// Scope is the resolved GitHub App installation scope (zero for a
	// non-github provider or an unwired client). The create handler reuses it
	// for the advisory admission screen's spec fetch (#3649) so it costs no
	// second installation lookup.
	Scope forge.CredentialScope
}

// writeCampaignSourceRefusal renders a campaignSourceRefusal onto the response
// with the SAME writeError call every inline refusal used before the extraction
// (#3647), so no status, code, message or details key changes.
func (s *Server) writeCampaignSourceRefusal(w http.ResponseWriter, r *http.Request, refusal *campaignSourceRefusal) {
	s.writeError(w, r, refusal.Status, refusal.Code, refusal.Message, refusal.Details)
}

// validateCampaignSourceShape validates the SOURCE-SHAPE half of a campaign
// create request: the repo owner/name split, the one-of epic_ref / items /
// grooming_source rule, and grooming_source's mutual exclusion + run_id/limit
// checks. It returns the trimmed epic ref and the split repo on success.
//
// Deliberately NOT here: pause_policy, operator_agent, working_dir and the
// Idempotency-Key. Those are PERSISTENCE knobs of the create path, not source
// shape — POST /v0/campaigns/preview rejects them as unknown body fields — so
// they stay inline in handleCreateCampaign. The `provider` selector IS source
// shape and is shared, but through its OWN helper
// (validateCampaignProviderSelector) rather than being folded in here, so that
// create's existing refusal PRECEDENCE — pause_policy/operator_agent/working_dir
// ahead of provider (#3645) — is preserved byte-for-byte.
func validateCampaignSourceShape(req createCampaignRequest) (epicRef, owner, name string, refusal *campaignSourceRefusal) {
	var ok bool
	owner, name, ok = splitRepoFullName(req.Repo)
	if !ok {
		return "", "", "", &campaignSourceRefusal{
			Status:  http.StatusBadRequest,
			Code:    "validation_failed",
			Message: "repo must be in owner/name form",
			Details: map[string]any{"field": "repo", "got": req.Repo},
		}
	}
	// epic_ref is OPTIONAL as of #2051, but an empty request still fails closed:
	// at least one of epic_ref / items must be present. epic_ref PRESENT keeps
	// the epic-sweep + optional items-subset path byte-identical; epic_ref ABSENT
	// with items present routes to the no-epic branch below.
	epicRef = strings.TrimSpace(req.EpicRef)
	if epicRef == "" && len(req.Items) == 0 && req.GroomingSource == nil {
		return "", "", "", &campaignSourceRefusal{
			Status:  http.StatusBadRequest,
			Code:    "validation_failed",
			Message: "one of epic_ref, items or grooming_source is required",
			Details: map[string]any{"field": "epic_ref"},
		}
	}
	// Classify a non-empty epic_ref at the server EDGE, before any forge
	// round-trip (#3648). ClassifyEpicRef is pure and fail-soft: the issue form
	// (the only form the epic path can resolve) flows through byte-identically,
	// so every ref accepted today is still accepted. A cross-repo ref and an
	// unrecognized ref are refused HERE with 422 — a same-repo epic ref is what
	// the epic path resolves, so these two are caller-input faults regardless of
	// which provider is configured, and refusing them early costs no round-trip.
	// This also fixes the pre-#3648 mis-classification the issue headlines: an
	// unparseable epic_ref used to collapse into a downstream 502
	// epic_children_query_failed (a transport code for caller input) on GitHub.
	// The GROUP-EPIC form is deliberately NOT refused here — its remedy must be
	// capability-aware (operator condition 1), so it is refused after provider
	// resolution in resolveCampaignSource.
	if epicRef != "" {
		switch workmgmt.ClassifyEpicRef(epicRef).Form {
		case workmgmt.EpicRefFormCrossRepo:
			return "", "", "", &campaignSourceRefusal{
				Status:  http.StatusUnprocessableEntity,
				Code:    "campaign_epic_ref_invalid",
				Message: "the epic is resolved inside the campaign's own repo, so a cross-repo owner/name#N reference names no epic here; pass an epic in this repo as N, #N or issue:N",
				Details: map[string]any{"field": "epic_ref", "got": epicRef, "epic_ref_form": string(workmgmt.EpicRefFormCrossRepo)},
			}
		case workmgmt.EpicRefFormUnrecognized:
			return "", "", "", &campaignSourceRefusal{
				Status:  http.StatusUnprocessableEntity,
				Code:    "campaign_epic_ref_invalid",
				Message: "epic_ref is not a recognized issue reference; pass N, #N or issue:N naming an epic issue in the campaign's repo",
				Details: map[string]any{"field": "epic_ref", "got": epicRef, "epic_ref_form": string(workmgmt.EpicRefFormUnrecognized)},
			}
		}
	}
	// grooming_source is the THIRD source and is MUTUALLY EXCLUSIVE with the
	// other two. Refusal, not precedence: three sources with a silent winner is
	// how an operator gets a campaign they did not ask for. Validated HERE, with
	// the other body checks and BEFORE the installation resolution, so the
	// conflict costs no forge round-trip.
	if req.GroomingSource != nil {
		if epicRef != "" {
			return "", "", "", &campaignSourceRefusal{
				Status:  http.StatusBadRequest,
				Code:    "validation_failed",
				Message: "grooming_source cannot be combined with epic_ref: an approved grooming order IS the item set",
				Details: map[string]any{"field": "grooming_source", "conflicts_with": "epic_ref"},
			}
		}
		if len(req.Items) > 0 {
			return "", "", "", &campaignSourceRefusal{
				Status:  http.StatusBadRequest,
				Code:    "validation_failed",
				Message: "grooming_source cannot be combined with items: an approved grooming order IS the item set",
				Details: map[string]any{"field": "grooming_source", "conflicts_with": "items"},
			}
		}
		if strings.TrimSpace(req.GroomingSource.RunID) == "" {
			return "", "", "", &campaignSourceRefusal{
				Status:  http.StatusBadRequest,
				Code:    "validation_failed",
				Message: "grooming_source.run_id is required",
				Details: map[string]any{"field": "grooming_source.run_id"},
			}
		}
		if req.GroomingSource.Limit < 0 {
			return "", "", "", &campaignSourceRefusal{
				Status:  http.StatusBadRequest,
				Code:    "validation_failed",
				Message: "grooming_source.limit must be >= 0 (0 means no cap)",
				Details: map[string]any{"field": "grooming_source.limit", "got": req.GroomingSource.Limit},
			}
		}
	}
	return epicRef, owner, name, nil
}

// validateCampaignProviderSelector validates the OPTIONAL request-level
// work-item provider selector (#3645). A non-empty value must name a LIVE
// registered provider, checked BEFORE the conventions load, the provider
// dispatch and the installation lookup — so a typo costs no forge round-trip and
// the refusal is reachable without a live forge. Both field/got and registered
// are already allow-listed in errors.go, and a 4xx is not redacted, so the
// caller learns the exact accepted set from the refusal. Empty/omitted falls
// through to the conventions-resolved provider (the unchanged default).
//
// SHARED by POST /v0/campaigns and POST /v0/campaigns/preview (#3647): a preview
// that could not be pointed at the provider the create would be pointed at would
// report a DAG assembled against a different issue tracker than the one the
// operator is about to campaign over — a divergence the shared resolver exists
// to rule out.
func validateCampaignProviderSelector(req createCampaignRequest) *campaignSourceRefusal {
	p := strings.TrimSpace(req.Provider)
	if p == "" {
		return nil
	}
	registered := registeredWorkItemProvidersFn()
	if containsRef(registered, p) {
		return nil
	}
	return &campaignSourceRefusal{
		Status:  http.StatusBadRequest,
		Code:    "validation_failed",
		Message: "provider must name a work-item provider this deployment has registered",
		Details: map[string]any{"field": "provider", "got": req.Provider, "registered": registered},
	}
}

// resolveCampaignSource resolves the item set a campaign would assemble over,
// shared VERBATIM by POST /v0/campaigns and POST /v0/campaigns/preview (#3647).
// It runs the work-management provider resolution, the (provider-gated) GitHub
// installation lookup, the grooming-order resolution, the
// epic-sweep-or-issue-set branch and the ratified-rank permutation, returning
// either the resolution or a typed refusal carrying the byte-identical
// status/code/message/details the inline form wrote.
//
// It is ONE helper rather than two implementations because a preview that
// diverges from what create would do is worse than no preview: every refusal an
// operator can hit at create is reachable at preview, by construction.
//
// requestStart is a PARAMETER, not re-anchored at this function's own entry, so
// the #3113 no-epic issue-set deadline keeps measuring from the CALLER's handler
// entry — see handleCreateCampaign's opening comment for why that anchor is
// load-bearing. Re-basing it here would silently widen the bounded span past the
// MCP client's 11-minute wall.
//
// owner/name are parameters rather than re-split from req.Repo so the split is
// performed exactly once, by validateCampaignSourceShape, which is also what
// refuses a malformed repo.
func (s *Server) resolveCampaignSource(ctx context.Context, requestStart time.Time, req createCampaignRequest, epicRef, owner, name string) (*campaignSourceResolution, *campaignSourceRefusal) {
	// Resolve the work-management provider (#3645). This runs AHEAD of the
	// GitHub App installation lookup below: the installation is irrelevant to a
	// non-GitHub tracker, and running it first meant a repo whose provider is
	// gitlab/jira died on 422 repo_not_installed before the provider was even
	// considered — which would make the request-level `provider` selector
	// decorative on any deployment that also has GitHub credentials wired.
	conv, err := conventionsLoader(ctx, req.Repo)
	if err != nil {
		return nil, &campaignSourceRefusal{
			Status:  http.StatusInternalServerError,
			Code:    "internal_error",
			Message: "could not load work-management conventions",
			Details: map[string]any{"error": err.Error()},
		}
	}
	providerID := resolveCampaignProviderID(&req, conv)
	provider, err := workItemProviderFor(providerID)
	if err != nil {
		var unk *workmgmt.UnknownProviderError
		if errors.As(err, &unk) {
			// TWO NAMED MODES behind one error (#3645), mirroring
			// handleFileProductReport's #3628 shape. Both messages stay STATIC
			// literals with the product-owned facts on the allow-listed
			// provider / registered / remedy detail keys, per the E67.15/#2587
			// raw-cause posture — unk.Error() as the message is a raw-cause
			// syntax the AST guard flags. The cause itself rides
			// internalCauseKey so writeError still joins it to error_ref in the
			// operator log rather than dropping it (E67.29 / #2631) — the AST
			// guard can prove the message is static but not that the cause is
			// retained, which is what
			// TestCreateCampaign_UnknownProvider_RedactsCauseJoinsInLog asserts
			// behaviourally.
			//
			// The handler REFUSES in mode m2 rather than silently substituting
			// the sole registered provider: silently retargeting an operator's
			// batch at a DIFFERENT issue tracker is the same class as the
			// grooming_source guard's "three sources with a silent winner is
			// how an operator gets a campaign they did not ask for", with a
			// larger blast radius. The request-level `provider` selector is
			// what makes the refusal ONE CALL away from corrected.
			if len(unk.Known) == 0 {
				// Mode m1: the deployment registered NO work-item provider at
				// all. That is operator configuration, not an unimplemented
				// provider, so the remedy names the WIRING whose absence leaves
				// the registry empty. `remedy` is a STATIC literal and is
				// allow-listed in errors.go, because a 501 is a 5xx and the
				// default-deny redactor would otherwise strip exactly the
				// actionable half of the refusal.
				return nil, &campaignSourceRefusal{
					Status:  http.StatusNotImplemented,
					Code:    "provider_unimplemented",
					Message: "this deployment has no work-item provider registered, so campaigns cannot be assembled",
					Details: map[string]any{
						"provider":       unk.ID,
						"registered":     unk.Known,
						"remedy":         "configure the GitHub App credentials (FISHHAWKD_GITHUB_APP_ID and FISHHAWKD_GITHUB_APP_PRIVATE_KEY_FILE) to register github_projects, or FISHHAWKD_GITLAB_BASE_URL and FISHHAWKD_GITLAB_TOKEN to register gitlab, so a work-item provider registers at startup",
						internalCauseKey: unk.Error(),
					},
				}
			}
			// Mode m2: providers ARE registered, but not the resolved id. The
			// remedy names BOTH the IN-BAND fix (the request-level selector,
			// correctable without a daemon restart) and the DURABLE ones. It
			// deliberately does NOT name FISHHAWKD_SINGLE_TENANT_PROVIDER: that
			// flag selects the single-tenant ACCOUNT's forge (ADR-057 Mode 1),
			// which feeds the conventions FETCH forge — it never sets
			// Conventions.Provider.
			return nil, &campaignSourceRefusal{
				Status:  http.StatusNotImplemented,
				Code:    "provider_unimplemented",
				Message: "the resolved work-item provider is not implemented",
				Details: map[string]any{
					"provider":       unk.ID,
					"registered":     unk.Known,
					"remedy":         "pass `provider` on this request naming one of the registered ids to correct it in-band, or change it durably via the repo's .fishhawk/work-management.yaml `provider:` field or the deployment-level FISHHAWKD_WORKMGMT_CONVENTIONS override",
					internalCauseKey: unk.Error(),
				},
			}
		}
		return nil, &campaignSourceRefusal{
			Status:  http.StatusInternalServerError,
			Code:    "internal_error",
			Message: "could not resolve work-item provider",
			Details: map[string]any{"error": err.Error()},
		}
	}

	// A GitLab group-epic ref is refused HERE, after provider resolution, so the
	// remedy names only campaign sources the RESOLVED provider actually supports
	// (operator condition 1 / #3648). A GitLab group epic is a Premium
	// group-level object v0 does not decompose; the alternative is to assemble
	// over the epic's child issues via items — but that is only a real remedy on
	// a provider implementing the items-mode capability (the gitlab provider
	// does since #3658; a File-only provider does not).
	// campaign_sources_supported rides the 422 details (4xx, so not subject to
	// the 5xx redactor). The message is a static literal selected by
	// capability — never interpolated from an error — so the
	// raw-cause AST guard is satisfied. Refused before the installation lookup so
	// it costs no forge round-trip.
	if epicRef != "" && workmgmt.ClassifyEpicRef(epicRef).Form == workmgmt.EpicRefFormGroupEpic {
		sources := campaignSourcesSupported(provider)
		msg := "a GitLab group epic is a Premium group-level object that Fishhawk's v0 epic decomposition does not model; this work-item provider supports no items campaign source yet, so its child issues cannot be assembled here — drive each issue standalone with fishhawk_start_run"
		if containsRef(sources, "items") {
			msg = "a GitLab group epic is a Premium group-level object that Fishhawk's v0 epic decomposition does not model; assemble the campaign over the epic's child issues by passing them as items with no epic_ref"
		}
		return nil, &campaignSourceRefusal{
			Status:  http.StatusUnprocessableEntity,
			Code:    "campaign_epic_ref_group_unsupported",
			Message: msg,
			Details: map[string]any{"field": "epic_ref", "got": epicRef, "epic_ref_form": string(workmgmt.EpicRefFormGroupEpic), "campaign_sources_supported": sources},
		}
	}

	// Resolve the App installation for the target repo (#713 / runs.go:498).
	// A runless create has no run row to carry the id, so resolve it directly:
	// the real GitHub provider needs it to query the epic's children.
	//
	// GATED ON THE RESOLVED PROVIDER (#3645): only the github_projects branch
	// needs it. A non-github provider leaves scope at its zero value, which IS
	// the existing unresolved-installation posture (forge.CredentialScope.IsZero)
	// and the same posture the GitLab provider already runs under (its
	// credentials are supplied at construction from FISHHAWKD_GITLAB_*). Mirrors
	// workitems.go's `conv.Provider == workmgmtgithub.ProviderName` guard.
	var scope forge.CredentialScope
	if s.cfg.GitHub != nil && providerID == workmgmtgithub.ProviderName {
		id, ierr := s.cfg.GitHub.GetRepoInstallation(ctx, forge.RepoRef{Owner: owner, Name: name})
		switch {
		case ierr == nil:
			scope = forge.FromGitHubInstallationID(id)
		case errors.Is(ierr, forge.ErrNotInstalled):
			return nil, &campaignSourceRefusal{
				Status:  http.StatusUnprocessableEntity,
				Code:    "repo_not_installed",
				Message: "GitHub App is not installed on the target repository",
				Details: map[string]any{"repo": req.Repo},
			}
		default:
			return nil, &campaignSourceRefusal{
				Status:  http.StatusBadGateway,
				Code:    "installation_resolution_failed",
				Message: "could not resolve the GitHub App installation for the target repo",
				Details: map[string]any{"error": ierr.Error()},
			}
		}
	}

	// The filing Target is shared by both branches (epic sweep + no-epic
	// item-set resolution).
	target := workmgmt.Target{
		Repo:    workmgmt.Repo{Owner: owner, Name: name},
		Scope:   scope,
		Project: conv.Project,
		Jira:    conv.Jira,
		// GitLab is the conventions' GitLab connection block, which
		// workmgmt.Target has carried since ADR-058 and this handler silently
		// dropped (#3645): a gitlab-provider campaign otherwise lost its
		// target-project override.
		GitLab: conv.GitLab,
	}

	// THE THIRD SOURCE (E54.6 / #2238). Resolve the approved grooming order
	// BEFORE the branch below, so its rank-ordered issue refs become the input
	// to the EXISTING #2051 no-epic item path — no bespoke assembly, board write
	// or dispatch path is added. The whole ladder runs against local
	// run/artifact/approval state, so every refusal is reachable without a live
	// forge. The order is read EXACTLY ONCE, here; nothing downstream re-reads a
	// report or a board.
	var groomingOrder *campaign.GroomingOrder
	var groomingProvenance *campaignGroomingSourcePayload
	var groomingGuard *campaign.GroomingCurrencyGuard
	itemRefs := req.Items
	if req.GroomingSource != nil {
		var gerr error
		groomingOrder, groomingProvenance, groomingGuard, gerr = s.resolveGroomingOrder(ctx, owner, name, req.Repo, req.GroomingSource)
		if gerr != nil {
			var gse *groomingSourceError
			if errors.As(gerr, &gse) {
				return nil, &campaignSourceRefusal{
					Status:  gse.Status,
					Code:    gse.Code,
					Message: gse.Message,
					Details: gse.Details,
				}
			}
			return nil, &campaignSourceRefusal{
				Status:  http.StatusInternalServerError,
				Code:    "internal_error",
				Message: "could not resolve the grooming order",
				Details: map[string]any{"error": gerr.Error()},
			}
		}
		itemRefs = groomingOrder.Refs
	}

	// Resolve the epic-children (or no-epic item-set) result to assemble from.
	// epic_ref PRESENT keeps the EpicChildrenQuerier sweep + optional
	// FilterToSubset path byte-identical; epic_ref ABSENT + items present routes
	// to the IssueSetDependencyResolver, which resolves each named issue's
	// depends_on directly (there is no epic sweep to derive the edge set from,
	// #2051). Both branches feed the same *EpicChildrenResult into
	// campaign.Assemble at the call site.
	var result *workmgmt.EpicChildrenResult
	if epicRef != "" {
		querier, ok := provider.(workmgmt.EpicChildrenQuerier)
		if !ok {
			return nil, &campaignSourceRefusal{
				Status:  http.StatusNotImplemented,
				Code:    "epic_children_unsupported",
				Message: "the configured work-item provider cannot query epic children",
				// The RESOLVED id (#3645), not conv.Provider: the 501 must name
				// the provider actually dispatched against, which the
				// request-level selector can override. campaign_sources_supported
				// (#3648) names the sources this provider DOES serve so the MCP
				// remedy renderer never advertises a mode that also 501s.
				Details: map[string]any{"provider": providerID, "campaign_sources_supported": campaignSourcesSupported(provider)},
			}
		}

		// Prefer the CAMPAIGN-ONLY capability when the provider has it (#4028):
		// it is EpicChildren plus the tracker's native "blocked by" relation, and
		// it fails closed on a native-read failure. EpicChildren stays the
		// fallback for a provider without it (gitlab already reads its native
		// links there) and is the method every NON-campaign consumer keeps
		// calling, so a native-read failure can never reach them.
		query := querier.EpicChildren
		if cq, ok := provider.(workmgmt.CampaignEpicChildrenQuerier); ok {
			query = cq.CampaignEpicChildren
		}
		result, err = query(ctx, workmgmt.EpicChildrenRequest{
			Target: target,
			Epic:   req.EpicRef,
			// An unlabelled or mislabelled child resolves to the repository
			// conventions' default tier (ADR-069 decision 4, #5316).
			DefaultAutonomy: s.conventionsAutonomyDefault(conv, req.Repo),
		})
		if err != nil {
			if refusal := nativeDependencyReadRefusal(err); refusal != nil {
				return nil, refusal
			}
			return nil, &campaignSourceRefusal{
				Status:  http.StatusBadGateway,
				Code:    "epic_children_query_failed",
				Message: "could not query the epic's children",
				Details: map[string]any{"error": err.Error()},
			}
		}

		// Narrow the children to the OPTIONAL requested subset (#2003) before
		// assembly. FilterToSubset fails closed on a ref that is not a child of the
		// epic (campaign_item_not_child) and re-classifies an included->excluded
		// depends_on into a dropped edge, which Assemble then surfaces as a dangling
		// dependency. Empty/omitted items is a no-op that sweeps every child.
		result, err = campaign.FilterToSubset(result, req.Items)
		if err != nil {
			// A ref that does not PARSE is caller input, and a DIFFERENT claim
			// from "is not a child of the epic" — it names no issue at all
			// (#2176). It is classified FIRST, on the shared
			// workmgmt.ErrInvalidItemRef sentinel the no-epic resolver also
			// wraps, so both assembly paths answer one code for one cause.
			// Status is unchanged at 422; only the code gains precision.
			if errors.Is(err, workmgmt.ErrInvalidItemRef) {
				return nil, &campaignSourceRefusal{
					Status:  http.StatusUnprocessableEntity,
					Code:    "campaign_item_ref_invalid",
					Message: err.Error(),
					Details: map[string]any{"epic_ref": req.EpicRef, "items": req.Items},
				}
			}
			if errors.Is(err, campaign.ErrItemNotChild) {
				return nil, &campaignSourceRefusal{
					Status:  http.StatusUnprocessableEntity,
					Code:    "campaign_item_not_child",
					Message: err.Error(),
					Details: map[string]any{"epic_ref": req.EpicRef, "items": req.Items},
				}
			}
			// Neither sentinel: the only remaining FilterToSubset failure is its
			// nil epic-children result invariant, which is a server bug rather
			// than caller input — correctly a 500.
			return nil, &campaignSourceRefusal{
				Status:  http.StatusInternalServerError,
				Code:    "internal_error",
				Message: "filter campaign items to subset failed",
				Details: map[string]any{"error": err.Error()},
			}
		}
	} else {
		// No-epic variant (#2051): items is the authoritative set. Resolve each
		// named issue's depends_on directly. A provider that cannot resolve an
		// arbitrary issue set (jira is interface-only in v0) fails 501, mirroring
		// the epic_children_unsupported shape.
		resolver, ok := provider.(workmgmt.IssueSetDependencyResolver)
		if !ok {
			return nil, &campaignSourceRefusal{
				Status:  http.StatusNotImplemented,
				Code:    "issue_set_resolution_unsupported",
				Message: "the configured work-item provider cannot resolve an explicit issue set without an epic",
				// The RESOLVED id (#3645), not conv.Provider — see the epic
				// branch's note above. campaign_sources_supported (#3648) names the
				// sources this provider DOES serve.
				Details: map[string]any{"provider": providerID, "campaign_sources_supported": campaignSourcesSupported(provider)},
			}
		}
		// Bound the resolution (#3113). The deadline is anchored at
		// requestStart (see handleCreateCampaign's opening comment), so the
		// budget covers the whole span the caller's client timeout measures,
		// not just the resolver call. The EPIC branch above is deliberately
		// untouched: it reads the sibling set in ONE ListSubIssues call plus,
		// on GitHub's campaign-only CampaignEpicChildren, one native
		// "blocked by" GraphQL read per child on a pool bounded at 8 in flight
		// (#4028) — a cheap read per child, NOT the per-item GetIssue plus
		// out-of-set target sweep this budget exists for. If epic sizes ever
		// make that tight, this is the deadline to extend to it.
		budget := s.issueSetResolutionBudget()
		resolveCtx, cancelResolve := context.WithDeadline(ctx, requestStart.Add(budget))
		result, err = resolver.ResolveDependencies(resolveCtx, workmgmt.IssueSetRequest{
			Target: target,
			// itemRefs is req.Items for the #2051 no-epic variant and the
			// grooming order's rank-ordered refs for the #2238 variant — one
			// resolution path, two ways of naming the set.
			Items: itemRefs,
			// An unlabelled or mislabelled issue resolves to the repository
			// conventions' default tier (ADR-069 decision 4, #5316).
			DefaultAutonomy: s.conventionsAutonomyDefault(conv, req.Repo),
		})
		cancelResolve()
		if err != nil {
			// The typed deadline outcome FIRST: the resolver returns
			// *workmgmt.IssueSetResolutionTimeout in preference to any wrapped
			// fetch error, and it carries honest counts. Surfacing it as a 504
			// with those counts is what turns "the request gave up" into an
			// actionable refusal naming a grooming_order_limit that provably
			// fits. Anything else keeps today's 502 byte-for-byte.
			var timeout *workmgmt.IssueSetResolutionTimeout
			if errors.As(err, &timeout) {
				details := map[string]any{
					"resolved":       timeout.Resolved,
					"items_total":    timeout.Total,
					"budget_seconds": int(budget / time.Second),
				}
				// SuggestedLimit 0 means "no value could be PROVEN to fit", so
				// the key is OMITTED rather than shipped as a 0 the operator
				// would read as a suggestion to request nothing.
				if timeout.SuggestedLimit > 0 {
					details["suggested_grooming_order_limit"] = timeout.SuggestedLimit
				}
				return nil, &campaignSourceRefusal{
					Status:  http.StatusGatewayTimeout,
					Code:    "issue_set_resolution_timeout",
					Message: "resolving the campaign's issue set exceeded the server's budget",
					Details: details,
				}
			}
			// A ref that does not PARSE is caller input, not a provider fault:
			// an operator typo in items used to triage as 502
			// issue_set_resolution_failed, sending the reader after a transport
			// problem that never happened (#2176). Classified AFTER the typed
			// timeout (whose counts must not be shadowed) and BEFORE the generic
			// 502, which stays byte-identical for every other resolver error.
			// The message is the resolver's own error, which names the offending
			// ref: it is OUR parse error, carrying no third-party response text,
			// and writeError's default-deny detail redactor applies to 5xx only.
			if errors.Is(err, workmgmt.ErrInvalidItemRef) {
				return nil, &campaignSourceRefusal{
					Status:  http.StatusUnprocessableEntity,
					Code:    "campaign_item_ref_invalid",
					Message: err.Error(),
					Details: map[string]any{"items": itemRefs},
				}
			}
			// A failed native "blocked by" read (#4028): classified AFTER the
			// typed timeout and the invalid-ref arm, BEFORE the generic 502, so
			// the refusal names the issue and the reason instead of a transport
			// failure.
			if refusal := nativeDependencyReadRefusal(err); refusal != nil {
				return nil, refusal
			}
			return nil, &campaignSourceRefusal{
				Status:  http.StatusBadGateway,
				Code:    "issue_set_resolution_failed",
				Message: "could not resolve the campaign's issue set",
				Details: map[string]any{"error": err.Error()},
			}
		}
	}

	// PERMUTE THE RESOLVED CHILDREN INTO RATIFIED RANK ORDER. Assemble stamps
	// each item's queue position from its index in res.Children, so this is what
	// makes the approved order the order items are CREATED in and therefore the
	// order ListCampaignItemsForCampaign (queue_position ASC) returns them and
	// the engine's Eligible slice works. Edges/DroppedEdges are untouched:
	// Assemble builds its index map from the actual Children order, so the DAG
	// is invariant under the permutation. A set mismatch is a 500, not a 4xx —
	// it means the provider returned a set the order did not name, which is a
	// bug rather than operator input.
	if groomingOrder != nil {
		result, err = campaign.ReorderByPriority(result, groomingOrder.Numbers)
		if err != nil {
			return nil, &campaignSourceRefusal{
				Status:  http.StatusInternalServerError,
				Code:    "internal_error",
				Message: "the resolved issue set does not match the grooming order",
				Details: map[string]any{"error": err.Error()},
			}
		}
	}

	return &campaignSourceResolution{
		Result:     result,
		Order:      groomingOrder,
		Provenance: groomingProvenance,
		Guard:      groomingGuard,
		Scope:      scope,
	}, nil
}

// nativeDependencyReadRemedies is the per-reason remedy the
// native_dependency_read_failed refusal names (#4028). Static literals, so the
// message stays product-owned.
var nativeDependencyReadRemedies = map[workmgmt.NativeDependencyReadReason]string{
	workmgmt.NativeReadTruncated:   `the relation reported more links than one read returns, so the edge set cannot be proven complete; remove "blocked by" links from the issue until it has at most 100, then retry`,
	workmgmt.NativeReadForbidden:   `the forge refused the read; grant the GitHub App installation Issues read permission on the repository, then retry`,
	workmgmt.NativeReadNotFound:    `the issue or its repository could not be found; check the ref and that the GitHub App can see the repository, then retry`,
	workmgmt.NativeReadUnsupported: `this deployment's forge client cannot read native "blocked by" links, so the campaign cannot be assembled without dropping edges; report it as a Fishhawk defect`,
	workmgmt.NativeReadFailed:      `the read failed (transport, a GraphQL error, or a host without issue dependencies); retry, and check the host serves the Issue.blockedBy relation if it persists`,
}

// nativeDependencyReadRefusal maps a campaign-path native dependency-relation
// read failure (#4028) onto the SHARED 502 native_dependency_read_failed
// refusal, or returns nil when err carries no *workmgmt.NativeDependencyReadError.
// Campaign assembly never degrades to a partial edge set, so the refusal names
// the issue whose relation could not be read and why. The message is built from
// the typed fields and static remedies only; the raw cause rides
// internalCauseKey to the server log, never the 5xx wire.
func nativeDependencyReadRefusal(err error) *campaignSourceRefusal {
	var nerr *workmgmt.NativeDependencyReadError
	if !errors.As(err, &nerr) {
		return nil
	}
	reason := nerr.Reason
	remedy, ok := nativeDependencyReadRemedies[reason]
	if !ok {
		reason = workmgmt.NativeReadFailed
		remedy = nativeDependencyReadRemedies[workmgmt.NativeReadFailed]
	}
	details := map[string]any{"reason": string(reason), internalCauseKey: err.Error()}
	msg := `could not read the native "blocked by" dependencies`
	if nerr.Issue > 0 {
		details["issue_ref"] = "issue:" + strconv.Itoa(nerr.Issue)
		msg += " of issue #" + strconv.Itoa(nerr.Issue)
	}
	msg += " (" + string(reason) + "): " + remedy
	return &campaignSourceRefusal{
		Status:  http.StatusBadGateway,
		Code:    "native_dependency_read_failed",
		Message: msg,
		Details: details,
	}
}

func satisfiedDependencyPayloads(edges []workmgmt.SatisfiedEdge) []satisfiedDependencyPayload {
	if len(edges) == 0 {
		return nil
	}
	out := make([]satisfiedDependencyPayload, 0, len(edges))
	for _, e := range edges {
		out = append(out, satisfiedDependencyPayload{
			From: e.From, To: e.To, State: e.State, StateReason: e.StateReason,
			Source: string(e.Source),
		})
	}
	return out
}

// Detail keys the campaign_dangling_dependency error carries, one per cause
// (#2120). They are the CONTRACT between this producer and the fishhawk-mcp
// consumer (campaign.go's startCampaign), which branches its operator remedy on
// their presence — so the source-to-consumer test drives DanglingDependencyDetails
// (below) and asserts the operator message rather than pinning the seam only with
// matching string literals in two files.
const (
	danglingNotChildKey           = "dangling_not_child"
	danglingExcludedIncompleteKey = "dangling_excluded_incomplete"
	// danglingClosedIncompleteKey / danglingStateUnreadableKey are the #2953
	// causes: a closed-but-not-completed target (no widen-the-batch remedy) and
	// an unreadable target (retry). Like the two above they are the CONTRACT with
	// the fishhawk-mcp remedy renderer.
	danglingClosedIncompleteKey = "dangling_closed_incomplete"
	danglingStateUnreadableKey  = "dangling_state_unreadable"
)

// auditCampaignDependencyElided is written once per create whose assembly elided
// at least one depends_on edge because its out-of-set target was already
// closed-and-completed (#2953). It is a best-effort SECOND copy of the create
// response's satisfied_dependencies block (the response is the convenience; this
// is the durable-enough chain record) — matching the campaign_grooming_source_
// resolved posture. It is an INTERNAL audit category, NOT an issue-comment
// surface.
const auditCampaignDependencyElided = "campaign_dependency_elided"

// DanglingDependencyDetails builds the campaign_dangling_dependency error's
// details map from a (possibly-wrapped) assembly error, categorizing the
// blocking edges so the MCP tool can name the real cause+remedy per cause
// without string-parsing the message (#2120). It always carries epic_ref; a
// typed *campaign.DanglingDependencyError additionally contributes the
// dangling_not_child / dangling_excluded_incomplete edge lists. A defensively-
// wrapped dangling error (no typed form) maps to just epic_ref. Exported so the
// fishhawk-mcp source-to-consumer test can thread the REAL details map into the
// operator-message render (binding condition 1(b) / #2120), rather than feeding
// the consumer hand-written details JSON.
func DanglingDependencyDetails(err error, epicRef string) map[string]any {
	details := map[string]any{"epic_ref": epicRef}
	var de *campaign.DanglingDependencyError
	if errors.As(err, &de) {
		if refs := edgeRefs(de.NotChild); len(refs) > 0 {
			details[danglingNotChildKey] = refs
		}
		if refs := edgeRefs(de.ExcludedIncomplete); len(refs) > 0 {
			details[danglingExcludedIncompleteKey] = refs
		}
		if refs := edgeRefs(de.ClosedIncomplete); len(refs) > 0 {
			details[danglingClosedIncompleteKey] = refs
		}
		if refs := edgeRefs(de.StateUnreadable); len(refs) > 0 {
			details[danglingStateUnreadableKey] = refs
		}
	}
	return details
}

// edgeRefs formats dropped depends_on edges as "issue:From->issue:To" strings
// for the campaign_dangling_dependency details map, so the MCP tool can branch
// its operator message on which categories are present (#2120). Returns nil for
// an empty slice so the caller omits the details key.
func edgeRefs(edges []workmgmt.DependsEdge) []string {
	if len(edges) == 0 {
		return nil
	}
	refs := make([]string, 0, len(edges))
	for _, e := range edges {
		// Target side routes through the single renderer DependsEdge.TargetRef
		// (#2956): a resolvable edge still renders `issue:To`, while an unresolvable
		// cross-repo/unparseable edge renders `unparsable:<digest>:"token"` instead
		// of the identity-less `issue:0`.
		refs = append(refs, "issue:"+strconv.Itoa(e.From)+"->"+e.TargetRef())
	}
	return refs
}

// handleListCampaigns implements GET /v0/campaigns. Offset-cursor
// paginated, optional repo + state filters, mirroring handleListRuns.
func (s *Server) handleListCampaigns(w http.ResponseWriter, r *http.Request) {
	if s.cfg.CampaignRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "campaign_repo_unconfigured",
			"campaigns endpoint requires a configured campaign repository", nil)
		return
	}
	q := r.URL.Query()
	limit, err := parseLimit(q.Get("limit"), campaignsDefaultLimit, campaignsMaxLimit)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			err.Error(), map[string]any{"field": "limit"})
		return
	}
	offset, err := decodeOffsetCursor(q.Get("cursor"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "cursor_invalid", err.Error(), nil)
		return
	}
	stateFilter := q.Get("state")
	if stateFilter != "" {
		if _, ok := validCampaignStates[stateFilter]; !ok {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"state must be one of pending, running, paused, awaiting_human, succeeded, failed, cancelled",
				map[string]any{"field": "state", "got": stateFilter})
			return
		}
	}

	// Scope the listing to the caller's workspace account (ADR-057 /
	// #1830), mirroring handleListRuns: a tenanted caller sees their
	// account's campaigns plus untenanted (NULL account_id) ones; an
	// untenanted caller (empty AccountID) is unconstrained, per
	// ListCampaignsFilter.AccountID's contract.
	accountFilter := IdentityFrom(r.Context()).AccountID

	// Fetch one extra row to compute the next cursor without a COUNT, the
	// same limit+1 trick handleListRuns uses.
	rows, err := s.cfg.CampaignRepo.ListCampaigns(r.Context(), campaign.ListCampaignsFilter{
		Repo:      q.Get("repo"),
		State:     stateFilter,
		AccountID: accountFilter,
		Limit:     limit + 1,
		Offset:    offset,
	})
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"list campaigns failed", map[string]any{"error": err.Error()})
		return
	}

	var nextCursor string
	if len(rows) > limit {
		nextCursor = encodeOffsetCursor(offset + limit)
		rows = rows[:limit]
	}
	// Repo-scoped narrowing (ADR-057 Amendment A2 / #2071), mirroring
	// handleListRuns: drop page rows whose repo the caller holds no forge
	// `read` on, strictly on top of the account filter. The cursor is computed
	// from the PRE-filter count, so a page can come back short while
	// next_cursor stays non-empty — following it to exhaustion still yields
	// every visible campaign exactly once.
	filter, ok := s.requestRepoFilter(w, r)
	if !ok {
		return
	}
	items := make([]campaignResponse, 0, len(rows))
	for _, c := range rows {
		allowed, ferr := filter.allows(r.Context(), c.Repo)
		if ferr != nil {
			s.writeRepoFilterUnavailable(w, r)
			return
		}
		if !allowed {
			continue
		}
		items = append(items, toCampaignResponse(c))
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"items":       items,
		"next_cursor": nextCursor,
	})
}

// validCampaignStates pins the closed set per docs/api/v0.openapi.yaml,
// defense-in-depth at the handler so a typo'd state filter surfaces a 400
// rather than reaching the DB layer.
var validCampaignStates = map[string]struct{}{
	string(campaign.StatePending): {},
	string(campaign.StateRunning): {},
	string(campaign.StatePaused):  {},
	// awaiting_human (E72.33 / #3660): the derived non-terminal state of a
	// campaign whose only open items are human-led. Listing by it is exactly how
	// an operator finds the campaigns owed human work, so the filter must admit
	// it rather than 400 validation_failed.
	string(campaign.StateAwaitingHuman): {},
	string(campaign.StateSucceeded):     {},
	string(campaign.StateFailed):        {},
	string(campaign.StateCancelled):     {},
}

// validPausePolicies pins the closed set of create-request pause_policy values
// per docs/api/v0.openapi.yaml, defense-in-depth at the handler so a typo
// surfaces a 400 rather than reaching the column CHECK at insert. The empty
// value is intentionally NOT here — it is the "omit, take the default" signal
// normalized to pause_campaign inside campaign.Persist.
var validPausePolicies = map[string]bool{
	string(campaign.PausePolicyPauseCampaign): true,
	string(campaign.PausePolicyPauseItem):     true,
}

// validateOperatorAgent validates the OPTIONAL campaign-level operator_agent
// override carried as raw JSON. It returns the bytes to store plus ok:
//   - empty/absent (len 0) or a JSON `null` literal -> (nil, true): no override
//     (each issue-run inherits its workflow contract — the unchanged default).
//   - a well-formed spec.OperatorAgent block (unknown fields rejected) ->
//     (raw, true): stored verbatim, opaque to the campaign package.
//   - anything else — malformed JSON, an unknown field, or a non-object —
//     -> (nil, false): the handler answers 400 validation_failed.
//
// Validating against the spec.OperatorAgent Go type with DisallowUnknownFields
// IS the v0 validation (no separate JSON schema), consistent with how
// pause_policy is validated in Go. The reused spec type is why no
// docs/spec/*.schema.json change — and so no schema-sync gate — is triggered.
func validateOperatorAgent(raw json.RawMessage) ([]byte, bool) {
	if len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, true
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var oa spec.OperatorAgent
	if err := dec.Decode(&oa); err != nil {
		return nil, false
	}
	return raw, true
}

// handleGetCampaign implements GET /v0/campaigns/{campaign_id}.
func (s *Server) handleGetCampaign(w http.ResponseWriter, r *http.Request) {
	if s.cfg.CampaignRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "campaign_repo_unconfigured",
			"campaigns endpoint requires a configured campaign repository", nil)
		return
	}
	id, err := uuid.Parse(r.PathValue("campaign_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"campaign_id must be a valid UUID",
			map[string]any{"field": "campaign_id", "got": r.PathValue("campaign_id")})
		return
	}
	c, err := s.cfg.CampaignRepo.GetCampaign(r.Context(), id)
	if err != nil {
		if errors.Is(err, campaign.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "campaign_not_found",
				"no campaign with that id", map[string]any{"campaign_id": id.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get campaign failed", map[string]any{"error": err.Error()})
		return
	}
	if !s.enforceCampaignAccount(w, r, id) {
		return
	}
	// Repo visibility (#2071): campaigns are NOT covered by the run-scoped
	// account middleware wrappers, so each campaign point read applies the
	// check itself. Point reads DENY (403 repo_forbidden) where lists filter.
	if !s.enforceRepoVisibility(w, r, c.Repo) {
		return
	}
	s.writeJSON(w, r, http.StatusOK, toCampaignResponse(c))
}

// enforceCampaignAccount applies the ownership check for an
// already-resolved campaign (ADR-057 / #1830), mirroring enforceAccount's
// posture for runs: a tenanted campaign whose account disagrees with the
// caller's Identity.AccountID → 403 account_forbidden; an untenanted
// campaign (NULL account_id → "") is allowed — the NULL-allow window a
// later E44 child closes. The account is read via the
// campaign.AccountGetter method (the domain Campaign type doesn't carry the
// column). The lookup is UNCONDITIONAL: AccountGetter is a REQUIRED part of
// campaign.Repository (E44.11 / #2074), so there is no longer a
// capability-absent branch that could degrade the gate to untenanted-allow —
// a repo cannot escape this check by not carrying the method.
//
// A lookup ERROR fails CLOSED (503), never open: a transient DB failure on
// the account probe must NOT fall through to untenanted-allow and disclose
// the already-resolved tenanted campaign to a caller from another account.
// This mirrors the mcp:run identity's account resolution in bearerAuth,
// whose written contract is "any lookup ERROR fails CLOSED with 503".
// Returns true when the request may proceed; on denial it writes the error
// envelope and returns false.
func (s *Server) enforceCampaignAccount(w http.ResponseWriter, r *http.Request, id uuid.UUID) bool {
	if s.cfg.CampaignRepo == nil {
		// Unconfigured repo: fail CLOSED like any other unresolvable
		// account. The sole caller (handleGetCampaign) rejects a nil repo
		// with campaign_repo_unconfigured before reaching here, so this is
		// belt-and-braces for the helper called directly — but it must NOT
		// be an allow, which is the shape of the bypass #2074/#2082 closed.
		s.writeDBUnavailable(w, r)
		return false
	}
	acct, err := s.cfg.CampaignRepo.GetCampaignAccountID(r.Context(), id)
	if err != nil {
		// Fail CLOSED: a probe error must never fall through to allow.
		s.writeDBUnavailable(w, r)
		return false
	}
	if acct == "" {
		// Untenanted (NULL account_id): allowed under any caller.
		return true
	}
	if IdentityFrom(r.Context()).AccountID != acct {
		s.writeError(w, r, http.StatusForbidden, "account_forbidden",
			"this campaign belongs to a different workspace account", nil)
		return false
	}
	return true
}

// handleListCampaignItems implements GET /v0/campaigns/{campaign_id}/items.
func (s *Server) handleListCampaignItems(w http.ResponseWriter, r *http.Request) {
	if s.cfg.CampaignRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "campaign_repo_unconfigured",
			"campaigns endpoint requires a configured campaign repository", nil)
		return
	}
	id, err := uuid.Parse(r.PathValue("campaign_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"campaign_id must be a valid UUID",
			map[string]any{"field": "campaign_id", "got": r.PathValue("campaign_id")})
		return
	}
	// ListCampaignItemsForCampaign returns an empty slice (not ErrNotFound)
	// for an unknown campaign id, so existence is checked explicitly via
	// GetCampaign first — a 404 for a missing campaign is more useful than an
	// ambiguous empty list.
	c, err := s.cfg.CampaignRepo.GetCampaign(r.Context(), id)
	if err != nil {
		if errors.Is(err, campaign.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "campaign_not_found",
				"no campaign with that id", map[string]any{"campaign_id": id.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get campaign failed", map[string]any{"error": err.Error()})
		return
	}
	// Repo visibility (#2071): the items of a campaign on a repo the caller
	// cannot read are as sensitive as the campaign itself.
	if !s.enforceRepoVisibility(w, r, c.Repo) {
		return
	}
	items, err := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(r.Context(), id)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"list campaign items failed", map[string]any{"error": err.Error()})
		return
	}
	out := make([]campaignItemResponse, 0, len(items))
	for _, it := range items {
		out = append(out, toCampaignItemResponse(it))
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"items": out})
}

// handleGetCampaignStatus implements GET /v0/campaigns/{campaign_id}/status:
// the campaign + its items + the engine's readiness rollup + the distilled
// next_action. This is the surface the operator-agent polls to drive a
// campaign.
func (s *Server) handleGetCampaignStatus(w http.ResponseWriter, r *http.Request) {
	if s.cfg.CampaignRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "campaign_repo_unconfigured",
			"campaigns endpoint requires a configured campaign repository", nil)
		return
	}
	id, err := uuid.Parse(r.PathValue("campaign_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"campaign_id must be a valid UUID",
			map[string]any{"field": "campaign_id", "got": r.PathValue("campaign_id")})
		return
	}
	c, err := s.cfg.CampaignRepo.GetCampaign(r.Context(), id)
	if err != nil {
		if errors.Is(err, campaign.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "campaign_not_found",
				"no campaign with that id", map[string]any{"campaign_id": id.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get campaign failed", map[string]any{"error": err.Error()})
		return
	}
	// Repo visibility (#2071): deny the status rollup for a campaign on a repo
	// the caller cannot read, BEFORE the reconcile-on-read pass — a denied
	// caller must not drive campaign state as a side effect of a read.
	if !s.enforceRepoVisibility(w, r, c.Repo) {
		return
	}
	items, err := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(r.Context(), id)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"list campaign items failed", map[string]any{"error": err.Error()})
		return
	}

	// Reconcile-on-read (E26.2 / #1481): settle any running item whose linked
	// run reached terminal and re-derive the campaign, mirroring the
	// campaigndriver ADVANCE pass. This is the local-native, driver-independent
	// advance trigger — the operator-agent already polls this surface to drive
	// the loop, so the rollup + next_action move in DAG order as each run is
	// driven to merge, with no auto-driver and no GHA. Best-effort and
	// idempotent: it NEVER fails the read (errors are logged and swallowed) and
	// a re-poll over an already-settled item performs no further transition
	// (the item/campaign transitions are state-guarded under the repo's SELECT
	// FOR UPDATE). When it settled anything, re-read so the rollup reflects the
	// fresh item + campaign state.
	if s.reconcileCampaignItemsOnRead(r.Context(), c, items) {
		if fresh, ferr := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(r.Context(), id); ferr == nil {
			items = fresh
		}
		if fc, ferr := s.cfg.CampaignRepo.GetCampaign(r.Context(), id); ferr == nil {
			c = fc
		}
	}

	// Monotone dependency refresh (E86.47 / #4358): re-read the tracker for
	// unstarted members and ADD newly observed edges. Gated on write:campaigns
	// (a read-scoped, run-bound or anonymous caller gets skipped_reason
	// insufficient_scope and the persisted DAG), then on account ownership +
	// repo visibility, and single-flight per campaign with a 30 s minimum
	// interval; it never fails the read. A committed change re-reads
	// the items (and, if that re-read fails, holds the committed edges on the
	// stale slice, as the start path does); an UNcommitted one (audit or write
	// failure) is held in every status response until a refresh records it,
	// so a newly blocked item is never reported eligible.
	refresh := s.refreshCampaignDependenciesForStatus(r.Context(), c, items)
	if refresh != nil && refresh.Committed && len(refresh.Added) > 0 {
		if fresh, ferr := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(r.Context(), id); ferr == nil {
			items = fresh
		} else {
			items = holdObservedEdges(items, &dependencyRefreshResult{observed: refresh.observed})
		}
	}
	items = holdObservedEdges(items, refresh)

	hold := s.campaignDispatchHoldForStatus(r.Context(), c)
	// Campaign-wide pending scope amendments (E86.85 / #4486), computed over
	// the FINAL item slice. Omitted (not computed) for a caller without
	// read:audit or on a read failure; the status read never fails on it.
	pending := s.campaignPendingAmendmentsForStatus(r.Context(), c, items)

	elig := campaign.NextEligible(items)
	// The per-item awaiting block (E88.4 / #4528): stage-state classification
	// for every caller; the decision sources gated by the same predicate as
	// pending_amendments, computed once per read.
	readable := campaignAmendmentsReadable(IdentityFrom(r.Context()))
	// The host dispatcher heartbeat loader (#5489): built once per status
	// call, lazy and memoised per item-run account. campaignItemAwaitingForStatus
	// calls it only for a readable caller's host_dispatcher block.
	loadHeartbeats := s.hostDispatcherHeartbeatLoaderForStatus(r.Context())
	holdViewer := s.requestHoldViewer(r.Context()) // once per request (#6198)
	out := make([]campaignItemResponse, 0, len(items))
	for _, it := range items {
		resp := toCampaignItemResponse(it)
		resp.Awaiting = s.campaignItemAwaitingForStatus(r.Context(), c, it, readable, pending, loadHeartbeats, holdViewer)
		out = append(out, resp)
	}
	body := map[string]any{
		"campaign": toCampaignResponse(c),
		"items":    out,
		"rollup":   toCampaignRollupPayload(elig),
		// The POST-reconcile campaign state feeds the terminal post-filter (#2681)
		// so a campaign that just derived terminal never advertises a refused verb.
		"next_action": computeCampaignNextAction(c.State, elig),
	}
	if refresh != nil {
		body["dependency_refresh"] = refresh.payload()
	}
	if hold != nil {
		ref := ""
		for _, it := range items {
			if it.ID == hold.HotfixItemID {
				ref = it.IssueRef
				break
			}
		}
		body["dispatch_hold"] = toDispatchHoldPayload(hold, ref)
	}
	if pending != nil {
		body["pending_amendments"] = pending
	}
	// all_stop (ADR-151 D5, #5710): the stops binding the campaign's
	// repository for the campaign's account, under the caller-aware render,
	// or all_stop_unavailable when the account or stop read failed.
	// Non-terminal campaigns with a wired store only; it never fails the read.
	if !c.State.IsTerminal() && s.cfg.AllStopStore != nil {
		var block *allStopBlock
		acct, aerr := s.cfg.CampaignRepo.GetCampaignAccountID(r.Context(), c.ID)
		unavailable := aerr != nil
		if aerr != nil {
			s.cfg.Logger.Warn("campaign account read failed; reporting all_stop_unavailable",
				"campaign_id", c.ID.String(), "error", aerr.Error())
		} else {
			block, unavailable = s.allStopStatusBlock(r.Context(), IdentityFrom(r.Context()), acct, c.Repo)
		}
		if block != nil {
			body["all_stop"] = block
		}
		if unavailable {
			body["all_stop_unavailable"] = true
		}
	}
	// The campaign driver's auto-start refusal (#4525), derived from config
	// and the POST-reconcile campaign row. Absent unless the driver runs, the
	// campaign is running and ResolveCampaignAutoStart refuses it.
	if refusal := s.campaignAutoStartRefusalForStatus(c); refusal != nil {
		body["auto_start_refusal"] = refusal
	}
	s.writeJSON(w, r, http.StatusOK, body)
}

// campaignDispatchHoldForStatus returns the campaign's active dispatch hold
// for the status read (#4234). A caller with campaignRefreshAccess (account
// owner + repo visible) lazily releases a DUE hold first, recorded under the
// system actor with trigger=status_read; any other caller only reads the hold
// and never drives a release. It never fails the read: a release or read
// failure is logged, and the hold that is still active is reported.
func (s *Server) campaignDispatchHoldForStatus(ctx context.Context, c *campaign.Campaign) *campaign.DispatchHold {
	if ok, _ := s.campaignRefreshAccess(ctx, c); ok {
		hold, err := s.releaseCampaignHoldIfDue(ctx, c, holdReleaseTriggerStatusRead)
		if err != nil {
			s.cfg.Logger.Warn("campaign status: dispatch hold release failed; reporting the hold as active",
				"campaign_id", c.ID.String(), "error", err.Error())
		}
		return hold
	}
	hold, err := s.cfg.CampaignRepo.GetDispatchHold(ctx, c.ID)
	if err != nil {
		s.cfg.Logger.Warn("campaign status: dispatch hold read failed",
			"campaign_id", c.ID.String(), "error", err.Error())
		return nil
	}
	return hold
}

// handleResumeCampaign implements POST /v0/campaigns/{campaign_id}/resume: the
// operator's hand-back after the auto-driver paged a human at a run gate
// (E25.7 / ADR-047 Track C). It flips the campaign paused → running (when the
// campaign itself was paused — the pause_campaign policy) AND every paused item
// paused → running, so the next driver tick re-engages the campaign and the
// continuation proceeds.
//
// It serves BOTH pause policies: under pause_campaign the campaign and the
// affected item are paused together; under pause_item only the item is paused
// while the campaign stays running. So "nothing to resume" is the joint
// condition — the campaign is not paused AND no item is paused — which yields
// 409 campaign_not_paused; a resume with any paused item proceeds even when the
// campaign is already running.
//
// The nil-CampaignRepo guard is checked BEFORE the write-scope check so an
// unconfigured deployment answers 503 (not 401), matching the read handlers and
// the 503-vs-404 route-registration idiom.
func (s *Server) handleResumeCampaign(w http.ResponseWriter, r *http.Request) {
	if s.cfg.CampaignRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "campaign_repo_unconfigured",
			"campaigns endpoint requires a configured campaign repository", nil)
		return
	}
	if !s.requireWriteScope(w, r, "write:campaigns") {
		return
	}
	id, err := uuid.Parse(r.PathValue("campaign_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"campaign_id must be a valid UUID",
			map[string]any{"field": "campaign_id", "got": r.PathValue("campaign_id")})
		return
	}

	c, err := s.cfg.CampaignRepo.GetCampaign(r.Context(), id)
	if err != nil {
		if errors.Is(err, campaign.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "campaign_not_found",
				"no campaign with that id", map[string]any{"campaign_id": id.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get campaign failed", map[string]any{"error": err.Error()})
		return
	}

	items, err := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(r.Context(), id)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"list campaign items failed", map[string]any{"error": err.Error()})
		return
	}
	var pausedItems []*campaign.Item
	for _, it := range items {
		if it.State == campaign.ItemStatePaused {
			pausedItems = append(pausedItems, it)
		}
	}

	// Nothing is paused on either axis — there is nothing to resume.
	if c.State != campaign.StatePaused && len(pausedItems) == 0 {
		s.writeError(w, r, http.StatusConflict, "campaign_not_paused",
			"campaign has no paused state to resume",
			map[string]any{"campaign_id": id.String(), "state": string(c.State)})
		return
	}

	// Resume the campaign first (pause_campaign policy). A same-state running
	// campaign (pause_item policy) is left untouched — only paused items move.
	if c.State == campaign.StatePaused {
		if _, err := s.cfg.CampaignRepo.TransitionCampaign(r.Context(), id, campaign.StateRunning); err != nil {
			var inv campaign.InvalidTransitionError
			if errors.As(err, &inv) {
				s.writeError(w, r, http.StatusConflict, "invalid_transition",
					err.Error(), map[string]any{"campaign_id": id.String()})
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"resume campaign failed", map[string]any{"error": err.Error()})
			return
		}
	}

	// Resume each paused item. Best-effort retryability: a transition error
	// surfaces 500, and because a retry re-enters with the still-paused items
	// (the joint condition above), it is not stranded by the campaign already
	// being running.
	for _, it := range pausedItems {
		if _, err := s.cfg.CampaignRepo.TransitionCampaignItem(r.Context(), it.ID, campaign.ItemStateRunning); err != nil {
			var inv campaign.InvalidTransitionError
			if errors.As(err, &inv) {
				s.writeError(w, r, http.StatusConflict, "invalid_transition",
					err.Error(), map[string]any{"item_id": it.ID.String()})
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"resume campaign item failed",
				map[string]any{"error": err.Error(), "item_id": it.ID.String()})
			return
		}
	}

	// Return the freshest campaign state.
	updated, err := s.cfg.CampaignRepo.GetCampaign(r.Context(), id)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get campaign after resume failed", map[string]any{"error": err.Error()})
		return
	}
	s.writeJSON(w, r, http.StatusOK, toCampaignResponse(updated))
}

// handleCancelCampaign implements POST /v0/campaigns/{campaign_id}/cancel: the
// operator's clean shutdown of an abandoned or rebuilt campaign (#2355). It marks
// every NON-terminal item cancelled and then the campaign itself cancelled, so an
// orphaned campaign stops showing as live `running` work in GET /v0/campaigns.
//
// RECOVERY CONTRACT — IDEMPOTENT AND CONVERGENT (operator condition 2). The
// cancellation is N independent item transitions followed by the campaign
// transition, WITHOUT a single wrapping transaction. It is safe because it is
// convergent: the campaign transition runs LAST, so any mid-loop failure leaves
// the campaign in a still-cancellable (non-terminal) state, and a re-invoke
// re-lists the items, skips the ones already cancelled (now terminal, excluded
// from the non-terminal filter — and TransitionCampaignItem is idempotent on a
// same-state item anyway), cancels the remainder, then transitions the campaign.
// So a partial failure never strands the campaign half-cancelled: re-invoking the
// verb completes it. Each item transition is individually state-guarded under the
// repo's SELECT FOR UPDATE, so a concurrent driver cannot race it into an
// inconsistent state.
//
// Cancelling a campaign deliberately does NOT cancel the linked RUNS — a run in
// flight keeps running; fishhawk_cancel_run owns run cancellation. The refusal,
// the tool description, and the API docs all say so.
//
// The nil-CampaignRepo guard is checked BEFORE the write-scope check so an
// unconfigured deployment answers 503 (not 401), matching the other campaign
// write handlers and the 503-vs-404 route-registration idiom.
func (s *Server) handleCancelCampaign(w http.ResponseWriter, r *http.Request) {
	if s.cfg.CampaignRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "campaign_repo_unconfigured",
			"campaigns endpoint requires a configured campaign repository", nil)
		return
	}
	if !s.requireWriteScope(w, r, "write:campaigns") {
		return
	}
	id, err := uuid.Parse(r.PathValue("campaign_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"campaign_id must be a valid UUID",
			map[string]any{"field": "campaign_id", "got": r.PathValue("campaign_id")})
		return
	}

	c, err := s.cfg.CampaignRepo.GetCampaign(r.Context(), id)
	if err != nil {
		if errors.Is(err, campaign.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "campaign_not_found",
				"no campaign with that id", map[string]any{"campaign_id": id.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get campaign failed", map[string]any{"error": err.Error()})
		return
	}

	// Terminal-state guard: a succeeded/failed/cancelled campaign admits no
	// further transition (campaign.State.IsTerminal), so cancel is refused 409
	// campaign_not_cancellable and the campaign row is left untouched.
	if c.State.IsTerminal() {
		s.writeError(w, r, http.StatusConflict, "campaign_not_cancellable",
			"campaign is already in a terminal state and cannot be cancelled",
			map[string]any{"campaign_id": id.String(), "state": string(c.State)})
		return
	}

	items, err := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(r.Context(), id)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"list campaign items failed", map[string]any{"error": err.Error()})
		return
	}

	// Capture the pre-transition campaign state for the audit BEFORE any write:
	// TransitionCampaign may mutate the shared campaign pointer (the in-memory fake
	// aliases it), so reading c.State after the write would report "cancelled" for
	// the audit "from" — same aliasing guard deriveCampaignAfterChange applies.
	fromState := c.State

	// Cancel every NON-terminal item (pending/blocked/running/paused -> cancelled
	// are all valid edges in campaignItemTransitions; a terminal item is left as
	// it stands). A transition failure surfaces an error and leaves the campaign
	// non-terminal, so a re-invoke re-lists and completes the cancellation.
	itemsCancelled := 0
	for _, it := range items {
		if it.State.IsTerminal() {
			continue
		}
		if _, err := s.cfg.CampaignRepo.TransitionCampaignItem(r.Context(), it.ID, campaign.ItemStateCancelled); err != nil {
			var inv campaign.InvalidTransitionError
			if errors.As(err, &inv) {
				s.writeError(w, r, http.StatusConflict, "invalid_transition",
					err.Error(), map[string]any{"item_id": it.ID.String()})
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"cancel campaign item failed",
				map[string]any{"error": err.Error(), "item_id": it.ID.String()})
			return
		}
		itemsCancelled++
	}

	// Cancel the campaign itself (pending/running/paused -> cancelled are all
	// valid). Runs last so the whole verb is convergent under a partial failure.
	updated, err := s.cfg.CampaignRepo.TransitionCampaign(r.Context(), id, campaign.StateCancelled)
	if err != nil {
		var inv campaign.InvalidTransitionError
		if errors.As(err, &inv) {
			s.writeError(w, r, http.StatusConflict, "invalid_transition",
				err.Error(), map[string]any{"campaign_id": id.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"cancel campaign failed", map[string]any{"error": err.Error()})
		return
	}

	s.emitCampaignAudit(r.Context(), categoryCampaignCancelled, map[string]any{
		"campaign_id":     id.String(),
		"from":            string(fromState),
		"items_cancelled": itemsCancelled,
	})

	s.writeJSON(w, r, http.StatusOK, toCampaignResponse(updated))
}

// Campaign audit categories the operator-driven start + reconcile-on-read path
// emits on the GLOBAL audit chain (E26.2 / #1481). They are the SAME free-form
// category strings the campaigndriver emits (campaigndriver/driver.go) — a
// campaign-linked run started/settled/advanced is the same surface whether the
// auto-driver or the operator-agent drove it — documented in
// docs/issue-comment-surfaces.md. They ride the global chain
// (AppendGlobalChained) because a campaign is not a run; the run linkage travels
// in the payload's run_id field.
const (
	categoryCampaignIssueStarted   = "campaign_issue_started"
	categoryCampaignIssueSettled   = "campaign_issue_settled"
	categoryCampaignAdvanced       = "campaign_advanced"
	categoryCampaignIssueRestarted = "campaign_issue_restarted"
	// categoryCampaignItemAutonomyRefreshed marks a reconcile-on-read autonomy
	// refresh: an item's stored tier was overwritten from the issue's live
	// autonomy:* label so a relabel unblocks a human-led item (#2355).
	categoryCampaignItemAutonomyRefreshed = "campaign_item_autonomy_refreshed"
	// categoryCampaignCancelled marks the operator cancel verb marking a
	// campaign and its unfinished items cancelled (#2355). It does NOT cancel
	// the linked runs (fishhawk_cancel_run owns that).
	categoryCampaignCancelled = "campaign_cancelled"
)

// startCampaignItemRunRequest is the POST /v0/campaigns/{campaign_id}/runs body.
// issue_ref + workflow_id are required; workflow_ref (empty = the repo's default
// branch) and runner_kind are optional. runner_kind is a per-item OVERRIDE
// (#4485): empty resolves through resolveCampaignItemRunnerKind's ladder — the
// campaign's recorded runner_kind, else 'local' when the campaign binds
// working_dir, else github_actions. There is deliberately NO idempotency_key field:
// the server does not dedup this create-link-transition sequence, so advertising
// one would be a field the server ignores (#1443 honesty). A caller that needs
// idempotency gates on the DAG eligibility instead — a re-POST against an
// already-running item is refused item_not_eligible.
type startCampaignItemRunRequest struct {
	IssueRef    string `json:"issue_ref"`
	WorkflowID  string `json:"workflow_id"`
	WorkflowRef string `json:"workflow_ref,omitempty"`
	RunnerKind  string `json:"runner_kind,omitempty"`
	// WorkingDir binds the minted run's local checkout (E48.69 / #2498) so the
	// later runner-spawning verbs inherit it. As of E48.87 / #2527 it is an
	// OVERRIDE of the campaign's own working_dir binding and is needed only when
	// the campaign carries none: empty falls through to the campaign binding,
	// and a local item with neither is refused working_dir_required. A non-empty
	// value that DIFFERS from the campaign binding is accepted as a deliberate
	// override (a campaign is a batch; an item in another checkout is
	// conceivable) and logged. When non-empty it must be absolute — the handler
	// 400s a relative value the same way POST /v0/runs does. The
	// DisallowUnknownFields decoder makes declaring the field mandatory for it
	// to be accepted at all.
	WorkingDir string `json:"working_dir,omitempty"`
	// AutoDispatch is the operator's explicit opt-in to the ADR-104 Q3
	// host-dispatcher mark on the minted item run (#5266), mirroring POST
	// /v0/runs (runRequest.AutoDispatch): optional, default false, "by operator
	// flag". true lets a fishhawk-mcp host dispatcher spawn the run's parked
	// local stages; omitted leaves the run unmarked for operator dispatch.
	// Nothing infers it from the deployment's driver posture. A run-bound
	// subject never reaches it: the route refuses every run-bound token.
	AutoDispatch bool `json:"auto_dispatch,omitempty"`
}

// handleStartCampaignItemRun implements POST /v0/campaigns/{campaign_id}/runs:
// the operator-driven, campaign-aware run start (E26.2 / #1481). For an
// issue_ref in the campaign it refuses unless the item is eligible per
// campaign.NextEligible (naming the blocking dependency on refusal). A
// deps-satisfied autonomy:low (human-led) item is refused at the primary DAG
// gate with a DISTINCT item_human_led code whose detail says a human must lead
// it — never "start the ref" (#1697); every other refusal keeps the generic
// item_not_eligible detail. On an eligible/restartable item it mints the
// run via Server.StartRunForCampaignIssue (carrying runner_kind so the local
// loop gets runner_kind:local, and working_dir so the minted run binds the
// operator's checkout that every later runner-spawning verb inherits — E48.69 /
// #2498), links it (claim-bound since #5266), transitions the item pending →
// running, and derives/advances the campaign so a pending campaign moves to
// running on its first dispatch. A non-empty non-absolute working_dir 400s
// validation_failed, mirroring POST /v0/runs.
//
// The minted run's runner kind is resolved FIRST, through the four-rung #4485
// ladder in resolveCampaignItemRunnerKind — an explicit per-item runner_kind
// (an override, recorded on the run row) > the campaign's recorded runner_kind
// (re-validated against run.ValidRunnerKinds) > 'local' when the campaign binds
// working_dir > the github_actions default. The applied kind and its source are
// stated in the 201 body's runner_kind_resolution and the campaign_issue_started
// audit payload.
//
// The minted run's checkout is resolved through the E48.87 / #2527 ladder —
// explicit per-item value (accepted even when it conflicts, as a deliberate
// override) > the campaign's own working_dir binding (re-validated absolute) >
// a working_dir_required 400 for an item whose RESOLVED runner kind is local
// with neither. Both ladders run BEFORE any mutation (item restart, run mint, link) so a refusal leaves no
// committed state.
//
// The nil-CampaignRepo guard is checked BEFORE the write-scope check so an
// unconfigured deployment answers 503 (not 401), matching the other campaign
// write handlers and the 503-vs-404 route-registration idiom.
//
// Since #5266 the mint, link and running transition go through the
// claim-before-mint core (startClaimedCampaignItemRun): the item is claimed in
// campaign_item_start_claims before any run is minted, so a start that races
// the campaign driver (or another operator) mints at most one run; a minted
// run that ends unlinked is cancelled and audited campaign_item_run_abandoned.
// The post-start tail (the campaign_issue_started emit and the pending /
// awaiting_human derive) runs on the core's detached, bounded start context
// (X1), so a client disconnect after the start cannot drop it. The route is an
// operator verb: EVERY run-bound (mcp:run:*) subject is refused 403
// run_token_forbidden before any read, claim or mint (#5266 X2), flagged with
// auto_dispatch or not. The optional auto_dispatch field stamps the ADR-104 Q3
// host-dispatcher mark by explicit operator flag only.
func (s *Server) handleStartCampaignItemRun(w http.ResponseWriter, r *http.Request) {
	if s.cfg.CampaignRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "campaign_repo_unconfigured",
			"campaigns endpoint requires a configured campaign repository", nil)
		return
	}
	if !s.requireWriteScope(w, r, "write:campaigns") {
		return
	}
	// Starting a campaign item run is an operator verb (#5266 X2): EVERY
	// run-bound (mcp:run:*) subject is refused, whether or not it sets
	// auto_dispatch, right after the scope gate and before the body decode,
	// any campaign read, claim or mint — the campaign_hotfix.go precedent.
	if _, runBound := runBoundTokenRunID(IdentityFrom(r.Context())); runBound {
		s.writeError(w, r, http.StatusForbidden, "run_token_forbidden",
			"a run-bound agent token may not start a campaign item run; starting an item (and its auto_dispatch host-dispatcher opt-in) is an operator action", nil)
		return
	}
	id, err := uuid.Parse(r.PathValue("campaign_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"campaign_id must be a valid UUID",
			map[string]any{"field": "campaign_id", "got": r.PathValue("campaign_id")})
		return
	}

	var req startCampaignItemRunRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body is not valid JSON or contains unknown fields",
			map[string]any{"error": err.Error()})
		return
	}
	if strings.TrimSpace(req.IssueRef) == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"issue_ref is required", map[string]any{"field": "issue_ref"})
		return
	}
	if strings.TrimSpace(req.WorkflowID) == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"workflow_id is required", map[string]any{"field": "workflow_id"})
		return
	}
	if req.RunnerKind != "" {
		if _, ok := run.ValidRunnerKinds[req.RunnerKind]; !ok {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"runner_kind must be one of github_actions, local",
				map[string]any{"field": "runner_kind", "got": req.RunnerKind})
			return
		}
	}
	// working_dir, when supplied, must be absolute (E48.69 / #2498) — the same
	// guard handleCreateRun applies at POST /v0/runs, so both run-minting
	// endpoints refuse a relative binding the same way. A relative value would
	// resolve against the daemon host's cwd and poison every later inheriting
	// verb. This is the transport-agnostic REST guard; the actionable
	// agent-facing 'local requires working_dir' refusal lives in the MCP layer.
	if req.WorkingDir != "" && !filepath.IsAbs(req.WorkingDir) {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"working_dir must be an absolute path",
			map[string]any{"field": "working_dir", "got": req.WorkingDir})
		return
	}

	c, err := s.cfg.CampaignRepo.GetCampaign(r.Context(), id)
	if err != nil {
		if errors.Is(err, campaign.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "campaign_not_found",
				"no campaign with that id", map[string]any{"campaign_id": id.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get campaign failed", map[string]any{"error": err.Error()})
		return
	}
	// A pending or running campaign can dispatch a new item run — and so, as of
	// #2681, can a terminal-FAILED one: a campaign whose LAST unsettled item
	// failed derives terminal (DeriveState: anyFailed && allTerminal) while that
	// item is still deps-satisfied and restartable, and refusing here made it
	// unrecoverable inside the campaign. The reopen happens strictly AFTER the
	// DAG gate below, so a failed campaign whose named item is NOT restartable is
	// still refused with the campaign left failed and nothing written.
	//
	// An AWAITING_HUMAN campaign (E72.33 / #3660) is likewise startable, and it is
	// precisely the campaign this verb exists for: the operator relabels its
	// autonomy:low item to autonomy:medium and starts it. The targeted
	// refreshOneItemAutonomy pass that makes the relabel visible runs AFTER this
	// gate, so refusing here would make the relabel path unreachable — the item
	// would be permanently unstartable inside the campaign.
	//
	// The remaining refusals are paused and cancelled/succeeded, and the detail
	// distinguishes them: a paused campaign has a forward verb (resume); a
	// cancelled or succeeded one is genuinely closed.
	if c.State != campaign.StatePending && c.State != campaign.StateRunning &&
		c.State != campaign.StateFailed && c.State != campaign.StateAwaitingHuman {
		detail := "campaign is cancelled or succeeded — it is closed and can start no further item runs; drive the issue standalone with fishhawk_start_run (the campaign will not track it)"
		if c.State == campaign.StatePaused {
			detail = "campaign is paused — resume it (fishhawk_resume_campaign) before starting an item run"
		}
		s.writeError(w, r, http.StatusConflict, "campaign_not_startable",
			detail,
			map[string]any{"campaign_id": id.String(), "state": string(c.State)})
		return
	}

	// Resolve the minted run's runner kind (#4485) BEFORE the checkout ladder,
	// which keys its working_dir_required rung on the RESOLVED kind: a campaign
	// that recorded runner_kind local with no checkout is refused rather than
	// minting a checkout-less local run.
	runnerKind, kindSource := resolveCampaignItemRunnerKind(req.RunnerKind, c)
	// An INHERITED value is re-validated — the smuggled-row guard, mirroring
	// the working_dir re-validation below: a bogus kind written onto a campaign
	// row by a direct DB write cannot bypass the create-time check by arriving
	// through a different door.
	if _, ok := run.ValidRunnerKinds[runnerKind]; kindSource == runnerKindSourceCampaign && !ok {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"the campaign's recorded runner_kind is not a valid runner kind ("+validRunnerKindsMessage+"); pass runner_kind for this item",
			map[string]any{"field": "runner_kind", "got": runnerKind, "campaign_id": id.String()})
		return
	}
	if kindSource == runnerKindSourceExplicit && c.RunnerKind != "" && req.RunnerKind != c.RunnerKind {
		s.cfg.Logger.Info("campaign item run overrides the campaign runner_kind",
			"campaign_id", id.String(),
			"issue_ref", req.IssueRef,
			"campaign_runner_kind", c.RunnerKind,
			"override_runner_kind", req.RunnerKind)
	}

	// Resolve the minted run's checkout through the campaign ladder (E48.87 /
	// #2527). The campaign binds the checkout ONCE at create; this is where an
	// item run inherits it, so the operator stops re-typing an identical
	// absolute path per item. Three rungs, in order:
	//
	//  1. An explicit per-item working_dir WINS — including when it DIFFERS from
	//     the campaign binding, which is ACCEPTED as a deliberate override
	//     rather than refused. Unlike resolveWorkingDirForRun's run binding
	//     (which anchors an in-flight run whose branch lineage already lives in
	//     one tree, so a conflict there is incoherent), a campaign is a BATCH:
	//     an item legitimately executing in a different checkout is conceivable,
	//     and refusing would make the parameter #2498 shipped useless as the
	//     override the issue calls it. The divergence is logged so the applied
	//     resolution is observable, and the minted run row carries the value
	//     that actually applied.
	//  2. Otherwise INHERIT the campaign's binding — re-validated through the
	//     same absolute-path gate an explicit value passes, so a relative value
	//     smuggled onto a campaign row (a direct DB write, or a row predating
	//     the create-time guard) cannot bypass validation by arriving through a
	//     different door.
	//  3. Otherwise, an item whose RESOLVED runner kind is local (#4485: an
	//     explicit value, or one inherited from the campaign) with no
	//     resolvable checkout is refused working_dir_required. This is #2498's rung-3 refusal relocated from
	//     the MCP tool to here, because the MCP layer cannot see the campaign's
	//     binding without a read; it stays transport-independent (it fires for
	//     stdio and HTTP MCP clients alike) and now also covers direct REST
	//     callers, which the MCP-only guard never did.
	workingDir := req.WorkingDir
	switch {
	case workingDir != "":
		if c.WorkingDir != "" && filepath.Clean(workingDir) != filepath.Clean(c.WorkingDir) {
			s.cfg.Logger.Info("campaign item run overrides the campaign working_dir binding",
				"campaign_id", id.String(),
				"issue_ref", req.IssueRef,
				"campaign_working_dir", c.WorkingDir,
				"override_working_dir", workingDir)
		}
	case c.WorkingDir != "":
		if !filepath.IsAbs(c.WorkingDir) {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"the campaign's bound working_dir is not an absolute path, so it cannot be inherited; pass an absolute working_dir for this item",
				map[string]any{"field": "working_dir", "got": c.WorkingDir, "campaign_id": id.String()})
			return
		}
		workingDir = c.WorkingDir
	case runnerKind == run.RunnerKindLocal:
		s.writeError(w, r, http.StatusBadRequest, "working_dir_required",
			"a local item run needs a resolvable checkout: bind working_dir once at fishhawk_start_campaign so every item run inherits it, or pass an absolute working_dir for this item",
			map[string]any{"field": "working_dir", "campaign_id": id.String(), "issue_ref": req.IssueRef})
		return
	}

	items, err := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(r.Context(), id)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"list campaign items failed", map[string]any{"error": err.Error()})
		return
	}
	var item *campaign.Item
	for _, it := range items {
		if it.IssueRef == req.IssueRef {
			item = it
			break
		}
	}
	if item == nil {
		s.writeError(w, r, http.StatusNotFound, "campaign_item_not_found",
			"no campaign item with that issue_ref",
			map[string]any{"campaign_id": id.String(), "issue_ref": req.IssueRef})
		return
	}
	// An EXPEDITED item (#4234) runs only under the workflow its hotfix
	// recorded; a different workflow_id is refused before any mutation.
	if e := item.Expedite; e != nil && e.Workflow != req.WorkflowID {
		s.writeError(w, r, http.StatusConflict, "campaign_item_workflow_mismatch",
			"this item was expedited by the campaign hotfix verb to run under workflow "+e.Workflow+"; start it with that workflow_id",
			map[string]any{"campaign_id": id.String(), "issue_ref": req.IssueRef,
				"recorded_workflow": e.Workflow, "got": req.WorkflowID})
		return
	}

	// Targeted autonomy refresh (#2355): re-read the ONE named item's autonomy:*
	// label BEFORE the DAG gate so a relabel-then-start succeeds without an
	// intervening status poll — an operator who relabels autonomy:low ->
	// autonomy:medium and immediately starts the item is not refused item_human_led
	// on a stale tier. Best-effort and fail-open on every guard; when it DID change
	// the tier, re-list so NextEligible below partitions on the fresh value. It runs
	// AFTER the campaign-state gate above, so it never widens the campaign-state
	// refusal surface (a paused/terminal campaign still refuses with no forge call).
	if refreshed, changed := s.refreshOneItemAutonomy(r.Context(), c, item); changed {
		item = refreshed
		if relisted, lerr := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(r.Context(), id); lerr == nil {
			items = relisted
			for _, it := range items {
				if it.IssueRef == req.IssueRef {
					item = it
					break
				}
			}
		} else {
			// Relist FAILED after the tier changed (#2355 fixup): the initial `items`
			// slice still carries the PRE-refresh tier for this item (against the real
			// repo its rows are value snapshots, so the SetCampaignItemAutonomy write
			// does not reach them). Patch the refreshed item into the stale slice IN
			// PLACE so the NextEligible gate below partitions on the FRESH tier. Without
			// this the gate reads the pre-refresh autonomy:low and refuses a
			// just-promoted item item_human_led even though its persisted tier is now
			// medium — the one branch where the best-effort refresh's fail-open works
			// against the operator.
			for i, it := range items {
				if it.IssueRef == req.IssueRef {
					items[i] = refreshed
					break
				}
			}
		}
	}

	// Dependency refresh for the TARGET (E86.47 / #4358), BEFORE the DAG gate so
	// a blocked-by added on the tracker after the campaign started holds the
	// item even with no intervening status poll. It runs only for a caller whose
	// account owns the campaign (or it is untenanted) and who can see the repo;
	// anyone else skips it entirely and the start proceeds exactly as before.
	// It FAILS CLOSED: an unreadable tracker or an unrecordable change starts
	// nothing, because starting past an unobserved dependency is the hazard.
	if refreshed, ok := s.refreshStartTarget(w, r, c, item, items); !ok {
		return
	} else if refreshed != nil {
		items = refreshed
		for _, it := range items {
			if it.IssueRef == req.IssueRef {
				item = it
				break
			}
		}
	}

	// DAG gate: refuse unless the item is eligible OR restartable per the pure
	// engine. On refusal, name the precise blocker — the first unmet dependency
	// for a blocked item, otherwise the item's current state — so the
	// operator-agent knows what to wait on. Restartable admits a deps-satisfied,
	// non-human-led CANCELLED (#1729) or FAILED (#1838) item: it has no eligible
	// forward path (cancelled/failed is terminal for auto-dispatch) but the
	// operator verb resets it. RestartCampaignItem accepts both from-states
	// (postgres.go). A REPLANNING item (#5379 — its plan was rejected) is
	// admitted through the same restart branch: RestartCampaignItem also accepts
	// replanning, clearing the rejected run's link and resetting to pending, and
	// the fresh run's plan prompt carries the rejection as prior-rejection
	// feedback.
	elig := campaign.NextEligible(items)
	isRestartable := containsRef(elig.Restartable, req.IssueRef)
	isReplanning := containsRef(elig.Replanning, req.IssueRef)
	if !containsRef(elig.Eligible, req.IssueRef) && !isRestartable && !isReplanning {
		// A deps-satisfied autonomy:low item is human-led (#1551 / E32.4): it is
		// refused with a DISTINCT item_human_led code whose detail names the
		// human-led reason and does NOT tell the caller to start a ref (its
		// next_action is attend_human_led, which names no startable ref — #1697).
		// Every other refusal keeps the generic item_not_eligible detail.
		if containsRef(elig.HumanLed, req.IssueRef) {
			s.writeError(w, r, http.StatusConflict, "item_human_led",
				humanLedDetail(), map[string]any{
					"campaign_id": id.String(),
					"issue_ref":   req.IssueRef,
					"item_state":  string(item.State),
				})
			return
		}
		s.writeError(w, r, http.StatusConflict, "item_not_eligible",
			ineligibilityDetail(item, items), itemNotEligibleDetails(id, req.IssueRef, item))
		return
	}

	// Defensive: a terminal-FAILED campaign is admitted ONLY to reopen a
	// restartable item. Under such a campaign every item is terminal by
	// construction (DeriveState's allTerminal conjunct), so Eligible is empty and
	// reaching here with !isRestartable is unreachable — but if it ever were
	// reachable, minting a run inside a still-failed campaign is the wrong
	// outcome, so refuse rather than fall through.
	if c.State == campaign.StateFailed && !isRestartable {
		s.writeError(w, r, http.StatusConflict, "campaign_not_startable",
			"campaign is failed and this item is not restartable, so there is nothing to reopen; drive the issue standalone with fishhawk_start_run (the campaign will not track it)",
			map[string]any{"campaign_id": id.String(), "state": string(c.State), "issue_ref": req.IssueRef})
		return
	}

	// Restart path (#1729 cancelled / #1838 failed): reset the restartable item
	// back to pending, clearing its stale run link, BEFORE the mint/link/transition flow — which
	// then runs unchanged over the now-pending item. The reset is atomic under
	// the repo's FOR UPDATE lock; capture the prior run/state for the restart
	// audit before RestartCampaignItem clears them.
	//
	// Under a TERMINAL-FAILED campaign (#2681) the item reset alone is not
	// enough — the campaign must be reopened too, or the very next status read
	// re-derives it terminal. Both writes go through
	// ReopenCampaignForItemRestart, ONE transaction holding row locks on the
	// campaign and the item, so no concurrent reconcile-on-read can observe a
	// running campaign whose every item is still terminal.
	//
	// A replanning item (#5379) takes this branch too, but never the reopen: a
	// replanning item keeps its campaign running (DeriveState), and the
	// defensive check above already refused one under a failed campaign.
	if isRestartable || isReplanning {
		priorState := string(item.State)
		priorRunID := ""
		if item.RunID != nil {
			priorRunID = item.RunID.String()
		}
		reopened := c.State == campaign.StateFailed
		var (
			resetItem     *campaign.Item
			reopenedCmp   *campaign.Campaign
			rerr          error
			restartFailed = "restart campaign item failed"
		)
		if reopened {
			restartFailed = "reopen campaign for item restart failed"
			reopenedCmp, resetItem, rerr = s.cfg.CampaignRepo.ReopenCampaignForItemRestart(r.Context(), id, item.ID)
		} else {
			resetItem, rerr = s.cfg.CampaignRepo.RestartCampaignItem(r.Context(), item.ID)
		}
		if rerr != nil {
			var inv campaign.InvalidTransitionError
			switch {
			case errors.As(rerr, &inv) && inv.Kind == "campaign":
				// Reopen only: the campaign left `failed` underneath us (a concurrent
				// reconcile re-derived it, or an operator cancelled it), so the
				// reopen no longer applies. NOTHING was written — the primitive's
				// single transaction rolled back.
				s.writeError(w, r, http.StatusConflict, "campaign_not_startable",
					"campaign is no longer in the terminal-failed state this restart would reopen; re-poll fishhawk_get_campaign_status and follow its next_action",
					map[string]any{"campaign_id": id.String(), "state": string(c.State), "issue_ref": req.IssueRef})
			case errors.As(rerr, &inv):
				// A concurrent restart/dispatch already moved the item off its
				// terminal state — it is no longer restartable.
				s.writeError(w, r, http.StatusConflict, "item_not_eligible",
					ineligibilityDetail(item, items), itemNotEligibleDetails(id, req.IssueRef, item))
			case errors.Is(rerr, campaign.ErrCampaignNotFound):
				// The CAMPAIGN row vanished (concurrently deleted) — reported under
				// the campaign-shaped code, never the item-shaped one, so the
				// operator is not sent hunting for a missing item (#2681 condition 3).
				s.writeError(w, r, http.StatusNotFound, "campaign_not_found",
					"no campaign with that id", map[string]any{"campaign_id": id.String()})
			case errors.Is(rerr, campaign.ErrNotFound):
				// The ITEM is missing — either genuinely gone or (from the reopen
				// primitive) owned by another campaign, which from this campaign's
				// perspective is the same thing. RestartCampaignItem's plain
				// ErrNotFound lands here unchanged.
				s.writeError(w, r, http.StatusNotFound, "campaign_item_not_found",
					"no campaign item with that issue_ref",
					map[string]any{"campaign_id": id.String(), "issue_ref": req.IssueRef})
			default:
				s.writeError(w, r, http.StatusInternalServerError, "internal_error",
					restartFailed,
					map[string]any{"error": rerr.Error(), "item_id": item.ID.String()})
			}
			return
		}
		item = resetItem
		if reopened {
			// Adopt the reopened campaign so the pending -> running derivation below
			// sees the fresh `running` state and does not re-derive it.
			c = reopenedCmp
			s.emitCampaignAudit(r.Context(), categoryCampaignAdvanced, map[string]any{
				"campaign_id": id.String(),
				"from":        string(campaign.StateFailed),
				"to":          string(campaign.StateRunning),
			})
		}
		s.emitCampaignAudit(r.Context(), categoryCampaignIssueRestarted, map[string]any{
			"campaign_id":  id.String(),
			"issue_ref":    item.IssueRef,
			"prior_run_id": priorRunID,
			"prior_state":  priorState,
		})
		// Re-list so the flow below sees the item as pending (run link cleared).
		refreshed, lerr := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(r.Context(), id)
		if lerr != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"list campaign items failed", map[string]any{"error": lerr.Error()})
			return
		}
		items = refreshed
	}

	// Defensive re-check: NextEligible already excludes linked/terminal/running
	// items, but confirm the running transition is reachable before minting a
	// run we could not link.
	if !campaign.ValidCampaignItemTransition(item.State, campaign.ItemStateRunning) {
		s.writeError(w, r, http.StatusConflict, "item_not_eligible",
			ineligibilityDetail(item, items), itemNotEligibleDetails(id, req.IssueRef, item))
		return
	}

	// Claim, mint, link and transition through the claim-before-mint core
	// (#5266). The mint carries the LADDER-RESOLVED runner kind (#4485) so a
	// local campaign's item runs get runner_kind:local without the caller
	// re-typing it, and the operator's explicit auto_dispatch opt-in (ADR-104
	// Q3) — one call site for both the eligible and the restart path, with
	// nothing inferring the mark from the deployment's driver posture. A
	// pre-mint resolution failure (installation/spec) surfaces 502, leaving
	// the item un-started (its claim released) for a retry.
	runRow, updatedItem, ok := s.startClaimedCampaignItemRun(w, r, itemStartRequest{
		Campaign: c,
		Item:     item,
		Params: StartRunForCampaignIssueParams{
			Repo:        c.Repo,
			IssueRef:    req.IssueRef,
			WorkflowID:  req.WorkflowID,
			WorkflowRef: req.WorkflowRef,
			RunnerKind:  runnerKind,
			// The LADDER-RESOLVED checkout (E48.87 / #2527), not req.WorkingDir: an
			// item run that passed none inherits the campaign's binding here, and the
			// minted run row therefore records the resolution that actually applied.
			WorkingDir:   workingDir,
			AutoDispatch: req.AutoDispatch,
		},
		Budgets: itemStartBudgets{Start: campaign.ItemStartBudget, Cleanup: campaign.ItemStartCleanupBudget},
		// The post-start tail runs on the core's detached, bounded start
		// context (#5266 X1), never r.Context(): the run, link and running
		// transition already committed, so a client disconnect must not drop
		// the campaign_issue_started marker or the campaign derive.
		OnStarted: func(ctx context.Context, runRow *run.Run, startedItem *campaign.Item) {
			s.campaignItemStartedTail(ctx, c, startedItem, runRow, runnerKind, kindSource)
		},
	})
	if !ok {
		return
	}

	s.writeJSON(w, r, http.StatusCreated, map[string]any{
		"run":  s.runResponseForViewer(r.Context(), runRow),
		"item": toCampaignItemResponse(updatedItem),
		// The applied runner kind and its source (#4485), so a caller that
		// omitted runner_kind sees which rung of the ladder decided it.
		"runner_kind_resolution": campaignRunnerKindResolution{RunnerKind: runnerKind, Source: kindSource},
	})
}

// campaignItemStartedTail is the operator item start's post-start tail, run
// on the claim-before-mint core's detached, bounded start context (#5266 X1).
//
// It emits the campaign_issue_started marker (best-effort, global chain), then
// derives the campaign forward: a pending campaign becomes running on its
// first dispatch — and so does an AWAITING_HUMAN one (E72.33 / #3660), so
// starting a just-relabelled item moves the campaign back to `running` in the
// SAME request instead of leaving it advertising attend_human_led until the
// next status poll. This is the START half of the relabel corner; the
// relabel-WITHOUT-start half is corrected by the status-read re-derive over
// the awaiting_human -> pending transition edge, not by this trigger.
// Best-effort — a derivation/transition failure does not unwind the started
// run (the run + link + item transition already committed); the next
// status-read reconcile re-derives.
func (s *Server) campaignItemStartedTail(ctx context.Context, c *campaign.Campaign, item *campaign.Item, runRow *run.Run, runnerKind, kindSource string) {
	s.emitCampaignAudit(ctx, categoryCampaignIssueStarted, map[string]any{
		"campaign_id": c.ID.String(),
		"issue_ref":   item.IssueRef,
		"run_id":      runRow.ID.String(),
		// The applied runner kind and why it applied (#4485).
		"runner_kind":        runnerKind,
		"runner_kind_source": kindSource,
	})
	if c.State == campaign.StatePending || c.State == campaign.StateAwaitingHuman {
		refreshed, lerr := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(ctx, c.ID)
		if lerr != nil {
			s.cfg.Logger.Warn("re-list items for campaign derivation failed; campaign left pending (status-read reconcile re-derives)",
				"campaign_id", c.ID.String(), "error", lerr.Error())
			return
		}
		s.deriveCampaignAfterChange(ctx, c, refreshed)
	}
}

// itemNotEligibleDetails is the details map of an item_not_eligible refusal
// from the item-start eligibility gates. When the item is already linked to a
// run (it is running, or settled with its run) the map carries run_id, so the
// caller learns WHICH run owns the item and can drive it rather than start
// another (#5266 X3).
func itemNotEligibleDetails(campaignID uuid.UUID, issueRef string, item *campaign.Item) map[string]any {
	d := map[string]any{
		"campaign_id": campaignID.String(),
		"issue_ref":   issueRef,
		"item_state":  string(item.State),
	}
	if item.RunID != nil {
		d["run_id"] = item.RunID.String()
	}
	return d
}

// The runner_kind_resolution sources (#4485), one per rung of
// resolveCampaignItemRunnerKind's ladder.
const (
	runnerKindSourceExplicit           = "explicit"
	runnerKindSourceCampaign           = "campaign"
	runnerKindSourceCampaignWorkingDir = "campaign_working_dir"
	runnerKindSourceDefault            = "default"
)

// campaignRunnerKindResolution is the 201 body's runner_kind_resolution: the
// runner kind the minted run was given and the ladder rung that chose it.
type campaignRunnerKindResolution struct {
	RunnerKind string `json:"runner_kind"`
	Source     string `json:"source"`
}

// resolveCampaignItemRunnerKind resolves a campaign item run's runner kind
// (#4485). An explicit per-item value wins (an override); else the campaign's
// recorded runner_kind; else 'local' when the campaign binds a working_dir —
// the rule that also covers every campaign created before runner_kind was
// recorded, since a bound checkout only means anything to a local runner; else
// the unchanged github_actions default. It returns the kind and the source
// naming the rung. Validation is the caller's: an explicit value was checked at
// decode, and an inherited one is re-validated by the handler.
func resolveCampaignItemRunnerKind(explicit string, c *campaign.Campaign) (string, string) {
	if explicit != "" {
		return explicit, runnerKindSourceExplicit
	}
	if c.RunnerKind != "" {
		return c.RunnerKind, runnerKindSourceCampaign
	}
	if strings.TrimSpace(c.WorkingDir) != "" {
		return run.RunnerKindLocal, runnerKindSourceCampaignWorkingDir
	}
	return run.RunnerKindGitHubActions, runnerKindSourceDefault
}

// containsRef reports whether ref is in refs.
func containsRef(refs []string, ref string) bool {
	for _, r := range refs {
		if r == ref {
			return true
		}
	}
	return false
}

// ineligibilityDetail returns a precise, operator-actionable reason an item is
// not eligible to start. A blocked item (pending/blocked with an unmet
// dependency) names the first depends_on ref not yet succeeded; any other state
// reports the item's current state.
func ineligibilityDetail(item *campaign.Item, items []*campaign.Item) string {
	switch item.State {
	case campaign.ItemStatePending, campaign.ItemStateBlocked:
		if dep, ok := firstUnmetDependency(item, items); ok {
			return "blocked on dependency " + dep + "; it must succeed before this item can start"
		}
		// No unmet dependency but still not eligible — almost always an
		// already-linked item (RunID set). Report the state.
		return "item is not eligible to start in state " + string(item.State)
	default:
		return "item is already in state " + string(item.State) + "; only an eligible (unstarted, dependencies-satisfied) item can be started"
	}
}

// humanLedDetail returns the refusal detail for a deps-satisfied autonomy:low
// (human-led) item. It single-sources the attend_human_led wording the campaign
// status surface already uses (computeCampaignNextAction, #1681) and, unlike
// ineligibilityDetail, does NOT tell the caller to start a ref — a human-led
// item's next_action names no startable ref (#1697).
func humanLedDetail() string {
	return "item is deps-satisfied but autonomy:low (human-led); a human must lead it — do not start an agent run (next_action: attend_human_led). The tier shown is re-read from the issue's autonomy:* label on each status poll and on this start verb (#2355); to drive it agent-led, relabel the issue (e.g. autonomy:low -> autonomy:medium) and re-poll fishhawk_get_campaign_status — if it still refuses, the label did not land"
}

// firstUnmetDependency returns the item's first depends_on ref whose target
// item has not succeeded (or is absent from the campaign), and ok=false when
// every dependency is satisfied.
func firstUnmetDependency(item *campaign.Item, items []*campaign.Item) (string, bool) {
	done := make(map[string]bool, len(items))
	for _, it := range items {
		if it.State == campaign.ItemStateSucceeded {
			done[it.IssueRef] = true
		}
	}
	for _, dep := range item.DependsOn {
		if !done[dep] {
			return dep, true
		}
	}
	return "", false
}

// reconcileCampaignItemsOnRead settles campaign items out of band and re-derives
// the campaign (E26.2 / #1481), mirroring the campaigndriver ADVANCE pass. It
// returns whether it settled anything so the caller can re-read the fresh item +
// campaign state. Two passes run:
//
//  1. RUN-LINKED terminal settle: a running item whose linked run reached a
//     terminal run state settles to the mapped item-terminal state. No-ops when
//     no run repository is wired (the local-native trigger needs run state).
//  2. ISSUE-CLOSED settle (#1558, extended #2029): a deps-satisfied item whose
//     GitHub issue is closed-as-completed settles succeeded, in two classes — a
//     RUN-LESS pending/blocked item (a human-led item that merged and closed
//     OUTSIDE the run lifecycle, which pass 1 can never see) AND a run-LINKED
//     item whose linked run went terminal-non-succeeded (cancelled/failed) but
//     was delivered out-of-band (the re-shaped-then-delivered case). Only a
//     closed-as-completed issue settles either class; an open or not_planned
//     closure never does. See settleIssueClosedItems.
//
// It is BEST-EFFORT and NEVER fails the read: every error is logged and
// swallowed. It is IDEMPOTENT: the item/campaign transitions go through the
// campaign repo's state-guarded SELECT FOR UPDATE transitions, so a concurrent
// re-poll cannot double-transition — a second pass over an already-settled item
// is a no-op (its state is no longer running/pending) and emits nothing.
// failedRunSettleTarget picks the on-read settle target for a running item
// whose settle-off run (runID) is terminal-failed (#5379): `replanning` when
// run.PlanRejected holds over that run's stages (an approver rejected its plan),
// `failed` otherwise. A stage-read error degrades to failed, WARN-logged — the
// pre-#5379 reading, which NextEligible still offers as Restartable. Mirrors
// campaigndriver's failedRunSettleTarget so both settle paths agree.
func (s *Server) failedRunSettleTarget(ctx context.Context, c *campaign.Campaign, it *campaign.Item, runID uuid.UUID) campaign.ItemState {
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.Warn("reconcile-on-read: list stages of failed run failed; item settles failed",
			"campaign_id", c.ID.String(), "item_id", it.ID.String(), "run_id", runID.String(), "error", err.Error())
		return campaign.ItemStateFailed
	}
	if run.PlanRejected(stages) {
		return campaign.ItemStateReplanning
	}
	return campaign.ItemStateFailed
}

func (s *Server) reconcileCampaignItemsOnRead(ctx context.Context, c *campaign.Campaign, items []*campaign.Item) bool {
	settledAny := false
	// Pass 1: run-linked terminal settle. Needs a run repository to read run
	// state; skipped when unwired (the run-less pass 2 below is independent).
	if s.cfg.RunRepo != nil {
		for _, it := range items {
			if it.State != campaign.ItemStateRunning || it.RunID == nil {
				continue
			}
			runRow, err := s.cfg.RunRepo.GetRun(ctx, *it.RunID)
			if err != nil {
				s.cfg.Logger.Warn("reconcile-on-read: get linked run failed; item left running",
					"campaign_id", c.ID.String(), "item_id", it.ID.String(), "run_id", it.RunID.String(), "error", err.Error())
				continue
			}
			if !runRow.State.IsTerminal() {
				continue
			}
			target, ok := mapRunTerminalToItemState(runRow.State)
			if !ok {
				s.cfg.Logger.Warn("reconcile-on-read: unmapped terminal run state; item left running",
					"campaign_id", c.ID.String(), "item_id", it.ID.String(), "run_state", string(runRow.State))
				continue
			}
			// Recovery-lineage walk (#1751): a linked run that failed category-B
			// may have been recovered via fishhawk_resume_run, which mints a
			// recovery child carrying parent_run_id = the failed run. Settling
			// straight off the failed run ignores that recovery and flips the
			// campaign failed after the recovered work merged. So when the linked
			// run is terminal-failed, walk its recovery descendants and settle off
			// the newest terminal one instead. A still-in-flight recovery
			// descendant leaves the item running (re-settled on a later read); no
			// descendants preserves today's failed settle.
			relinkID := it.RunID
			if runRow.State == run.StateFailed {
				desc, inFlight := s.newestTerminalRecoveryDescendant(ctx, *it.RunID)
				if inFlight {
					continue
				}
				if desc != nil {
					dtarget, dok := mapRunTerminalToItemState(desc.State)
					if dok {
						target = dtarget
						id := desc.ID
						relinkID = &id
					}
				}
			}
			// Plan-rejected settle (#5379): when the run the item settles off
			// failed because an approver rejected its plan, the item is
			// `replanning` (awaiting the operator's restart verb), not failed.
			if target == campaign.ItemStateFailed {
				target = s.failedRunSettleTarget(ctx, c, it, *relinkID)
			}
			if !campaign.ValidCampaignItemTransition(it.State, target) {
				continue
			}
			if _, err := s.cfg.CampaignRepo.TransitionCampaignItem(ctx, it.ID, target); err != nil {
				s.cfg.Logger.Warn("reconcile-on-read: settle item transition failed; left for next read",
					"campaign_id", c.ID.String(), "item_id", it.ID.String(), "target", string(target), "error", err.Error())
				continue
			}
			// Re-link the item to the recovery descendant it settled off, so the
			// item's run_id reflects the run that actually produced the outcome
			// (provenance). Best-effort: a link failure logs and does not unwind
			// the settled transition.
			if relinkID != it.RunID {
				if _, err := s.cfg.CampaignRepo.SetCampaignItemRun(ctx, it.ID, relinkID); err != nil {
					s.cfg.Logger.Warn("reconcile-on-read: relink item to recovery descendant failed; item settled but link stale",
						"campaign_id", c.ID.String(), "item_id", it.ID.String(), "run_id", relinkID.String(), "error", err.Error())
				}
			}
			settledAny = true
			s.emitCampaignAudit(ctx, categoryCampaignIssueSettled, map[string]any{
				"campaign_id": c.ID.String(),
				"issue_ref":   it.IssueRef,
				"run_id":      relinkID.String(),
				"outcome":     string(target),
			})
		}
	}
	// Pass 2: run-less issue-closed settle (#1558). Independent of the run
	// repository — it reads GitHub issue state — so it runs even when RunRepo is
	// unwired. Uses the item states as they stand after pass 1.
	if s.settleIssueClosedItems(ctx, c, items) {
		settledAny = true
	}
	if !settledAny {
		return false
	}
	// Re-derive the campaign over the freshly-settled items, unless it is
	// paused (sticky — a paused campaign re-engages only on resume, never on a
	// derivation; mirrors the driver's deriveAndTransition guard).
	if c.State != campaign.StatePaused {
		refreshed, err := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(ctx, c.ID)
		if err != nil {
			s.cfg.Logger.Warn("reconcile-on-read: re-list items after settle failed; campaign not re-derived",
				"campaign_id", c.ID.String(), "error", err.Error())
		} else {
			s.deriveCampaignAfterChange(ctx, c, refreshed)
		}
	}
	return true
}

// issueClosedCandidate is one item settleIssueClosedItems' Phase 1 selected for
// settling, carrying the classifier's target state and the issue's real
// state_reason (which the audit payload reports verbatim rather than assuming a
// completion).
type issueClosedCandidate struct {
	item        *campaign.Item
	target      campaign.ItemState
	stateReason string
}

// classifyClosedIssueOutcome maps a forge issue's (state, state_reason) onto the
// campaign-item terminal state its closure means, for the reconcile-on-read
// issue-closed settle (#1558/#2029, extended #3563). It returns ok=false when
// the issue is NOT a settle candidate at all, which leaves the item exactly as
// it stands today.
//
// The enumeration is FAIL-CLOSED — only three (state, state_reason) pairs
// settle anything:
//
//	closed + "completed"  -> succeeded: the work was DELIVERED out of band.
//	closed + "not_planned" -> cancelled: the work was ABANDONED. It was never
//	  delivered, so settling it succeeded would seed the engine's done-set and
//	  unblock dependents on work nobody did.
//	closed + "duplicate"   -> cancelled: likewise a NON-delivery closure. The
//	  delivering issue is the duplicate's target, not this item.
//
// EVERYTHING ELSE returns ok=false and is left unsettled: an OPEN issue, a
// closed issue carrying "reopened", a closed issue with an EMPTY reason, and
// any state_reason GitHub may add in future. That default arm is the control
// that keeps an unrecognised closure from being silently read as a delivery —
// the fail-closed direction — and it is what makes this function safe against
// the documented value set turning out not to be exhaustive.
func classifyClosedIssueOutcome(state, stateReason string) (campaign.ItemState, bool) {
	if state != "closed" {
		return "", false
	}
	switch stateReason {
	case "completed":
		return campaign.ItemStateSucceeded, true
	case "not_planned", "duplicate":
		return campaign.ItemStateCancelled, true
	default:
		return "", false
	}
}

// settleIssueClosedItems is reconcile-on-read pass 2 (#1558, extended #2029 and
// #3563): the issue-closed settle for a campaign item resolved OUTSIDE the run
// lifecycle. It reads the item's forge issue and settles it off the CLOSURE the
// forge already recorded, per classifyClosedIssueOutcome's fail-closed
// enumeration — closed+completed settles SUCCEEDED (delivered out of band),
// closed+not_planned and closed+duplicate settle CANCELLED (abandoned, never
// delivered). Any other issue state leaves the item exactly as it stands.
//
// Two candidate classes settle, both stamped resolved_by=issue_closed:
//
//	A (not-yet-run): a run-less pending/blocked item — e.g. a human-led
//	  (autonomy:low) issue merged and closed by a maintainer PR OUTSIDE any run,
//	  or an issue abandoned before anyone started it. Settled via
//	  SettleCampaignItemForClosedIssue, which writes the target state and the
//	  provenance marker in ONE statement; its campaign_issue_settled marker
//	  carries settled_via=issue_closed and NO run_id.
//	B (out-of-band terminal, #2029): a run-LINKED item whose linked run went
//	  terminal-non-succeeded (cancelled/failed) — a re-shaped-then-delivered item
//	  whose dead run left it terminal but whose issue is now closed-as-completed.
//	  A terminal item cannot go succeeded through the transition table (it refuses
//	  every terminal from), so it is settled via the guard-bypassing
//	  SettleCampaignItemOutOfBand, which RETAINS the run link; its marker carries
//	  settled_via=issue_closed AND the retained run_id (the distinguishing field).
//	  Class B settles only on a COMPLETED closure: a not_planned/duplicate
//	  closure of an already-terminal item would change nothing (the item is
//	  already cancelled/failed), so it is not a candidate.
//
// WHY A CANCELLED SETTLE IS NOT RE-OFFERED FOR RESTART. An item cancelled here
// was ABANDONED at the forge, unlike an operator cancellation, which is merely
// halted and has a forward path. The resolved_by marker written atomically with
// the state is what campaign.NextEligible reads to keep it out of the
// Restartable slice — and because handleStartCampaignItemRun's DAG gate is that
// SAME NextEligible call, one control also makes the operator start verb refuse
// it.
//
// NO depends_on GATE ON THE SETTLE DECISION (#3563 — this REPLACES #1558's
// wave-order rule). #1558 refused to settle a closed item until every depends_on
// ref had succeeded, to "preserve wave order". That rationale does not hold: the
// campaign DAG orders DISPATCH — which item may mint a RUN next — and a settle
// mints no run. It only recognises an outcome the forge has ALREADY recorded.
// Holding the recognition back parked a closed item non-terminal for as long as
// its dependency stayed open, and forever when that dependency was human-led,
// cancelled, or abandoned (the #3563 report: an item parked four days behind a
// dependency's own settle). So a closed issue settles on the poll that observes
// the closure, whatever its deps are doing. Two consequences, both intended:
//
//   - a dependent of a settled-SUCCEEDED item becomes Eligible on the SAME poll,
//     one poll earlier than before. That is correct — its declared dependency IS
//     delivered, which is precisely what closed-as-completed records.
//   - a dependent of a settled-CANCELLED item stays BLOCKED, because a cancelled
//     ref never enters the done-set. An abandoned dependency unblocks nothing.
//
// Returns whether it settled anything so the caller re-derives and re-reads.
//
// SOLE SETTLE SITE: reconcileCampaignItemsOnRead (this pass's only caller) is
// the ONLY place a run-less issue-closed item is settled. The create path
// (handleCreateCampaign) performs NO settle, so the FIRST status read of a
// campaign is the effective assembly-time settle — the MCP start_campaign flow
// reads status immediately after assembly, so a chain of already-closed
// children converges on that first read (#1758).
//
// SINGLE READ, SINGLE PASS: closed status is resolved via GitHub at most ONCE
// per item, and — with the depends_on gate gone — every candidate settles in ONE
// in-memory pass. The #1558 fixpoint loop existed solely to converge a
// closed-C-depends_on-closed-D chain within one read despite that gate; with no
// gate to converge against, a single pass settles every candidate regardless of
// iteration order.
//
// BEST-EFFORT and FAIL-CLOSED: every guard leaves the item unsettled and NEVER
// fails the read — a nil GitHub client, a repo not in owner/name form, an
// installation-resolution error, a GetIssue error, an unparseable issue_ref, an
// open issue, and any unrecognised state_reason each logs (where useful) and
// skips. The repo installation is resolved at most ONCE per reconcile (lazily,
// only when a candidate item exists) and cached across items; the pass
// short-circuits entirely when GitHub is unwired.
func (s *Server) settleIssueClosedItems(ctx context.Context, c *campaign.Campaign, items []*campaign.Item) bool {
	if s.cfg.GitHub == nil {
		return false
	}
	owner, name, ok := splitRepoFullName(c.Repo)
	if !ok {
		s.cfg.Logger.Warn("reconcile-on-read: campaign repo not in owner/name form; run-less settle pass skipped",
			"campaign_id", c.ID.String(), "repo", c.Repo)
		return false
	}

	// Phase 1 (GitHub reads, at most ONCE per item): the ONE GetIssue per item
	// serves BOTH the settle candidacy check AND the autonomy refresh (#2355), so
	// no new GitHub call CLASS is introduced. The fetch set is the AUTONOMY-RELEVANT
	// set — any item in pending/blocked/failed/cancelled, i.e. every state where
	// campaign.NextEligible still consults Autonomy to partition (running/succeeded/
	// paused route nothing on autonomy: running/succeeded don't consult it, and a
	// PAUSED item is bucketed by NextEligible BEFORE any autonomy check, so its tier
	// is never read — leaving it unfetched is correct). The settle candidate classes
	// A and B are a SUBSET of that set, so the union equals the autonomy-relevant
	// set; the widening does add reads on some polls — for run-less terminal
	// (cancelled/failed with no run link) and run-linked non-running (pending/blocked
	// carrying a run link) items — over the settle-only fetch, honestly NOT parity.
	// Each fetched issue is kept in `fetched` keyed by item id for the refresh pass.
	// Every fail-closed guard applies here EXCEPT the depends_on gate — Phase 2
	// enforces that in-memory so the closed-status read happens exactly once per item
	// and the fixpoint never re-reads GitHub.
	var candidates []issueClosedCandidate
	fetched := make(map[uuid.UUID]*githubclient.Issue, len(items))
	var scope forge.CredentialScope
	instResolved := false
	for _, it := range items {
		// Two candidate classes settle here (both gated on closed-as-completed):
		//   A (run-less delivery): a run-less item in a settleable pending/blocked
		//     state — a human-led issue merged and closed OUTSIDE any run.
		//   B (out-of-band delivery, #2029): a run-LINKED item whose linked run
		//     went terminal-non-succeeded (cancelled/failed) — a re-shaped-then-
		//     delivered item whose dead run left it terminal but whose issue is now
		//     closed-as-completed. Pass 1 already mapped the terminal run onto the
		//     item state, so no RunRepo read is needed here.
		// A running item is pass 1's; a succeeded item is already settled.
		isClassA := it.RunID == nil &&
			(it.State == campaign.ItemStatePending || it.State == campaign.ItemStateBlocked)
		isClassB := it.RunID != nil &&
			(it.State == campaign.ItemStateCancelled || it.State == campaign.ItemStateFailed)
		// Replanning class (#5379): a run-linked item whose plan an approver
		// rejected, awaiting the operator's replan. Its issue may be re-scoped
		// and then delivered (or abandoned) outside the campaign, so a closure
		// settles it — completed -> succeeded, not_planned/duplicate ->
		// cancelled — or it would strand non-terminal forever.
		isReplanning := it.RunID != nil && it.State == campaign.ItemStateReplanning
		// Autonomy-relevant: every state where NextEligible partitions on the tier
		// (replanning too: a relabelled autonomy:low replanning item is HumanLed).
		// The settle classes are a subset, so this predicate governs the fetch set.
		autonomyRelevant := it.State == campaign.ItemStatePending ||
			it.State == campaign.ItemStateBlocked ||
			it.State == campaign.ItemStateFailed ||
			it.State == campaign.ItemStateCancelled ||
			it.State == campaign.ItemStateReplanning
		if !autonomyRelevant {
			continue
		}
		number, ok := parseIssueTriggerRef(it.IssueRef)
		if !ok {
			// A non issue:N ref (e.g. a Jira key) has no GitHub issue to read.
			continue
		}
		// Resolve the installation lazily on the first candidate, then reuse it.
		if !instResolved {
			id, err := s.cfg.GitHub.GetRepoInstallation(ctx, forge.RepoRef{Owner: owner, Name: name})
			if err != nil {
				s.cfg.Logger.Warn("reconcile-on-read: resolve installation failed; run-less settle + autonomy refresh pass skipped",
					"campaign_id", c.ID.String(), "repo", c.Repo, "error", err.Error())
				return false
			}
			scope = forge.FromGitHubInstallationID(id)
			instResolved = true
		}
		issue, err := s.cfg.GitHub.GetIssue(ctx, scope, forge.RepoRef{Owner: owner, Name: name}, number)
		if err != nil {
			s.cfg.Logger.Warn("reconcile-on-read: get issue failed; item left unsettled and tier unrefreshed",
				"campaign_id", c.ID.String(), "item_id", it.ID.String(), "issue_ref", it.IssueRef, "error", err.Error())
			continue
		}
		// Keep the issue for the autonomy refresh (its Labels carry the live tier).
		fetched[it.ID] = issue
		// Settle candidacy is class A/B AND a recognised closure. An open issue,
		// or a closed one whose state_reason the fail-closed classifier does not
		// recognise, is left unsettled (but its tier is still refreshed below
		// from the same fetch).
		if !isClassA && !isClassB && !isReplanning {
			continue
		}
		target, ok := classifyClosedIssueOutcome(issue.State, issue.StateReason)
		if !ok {
			continue
		}
		// Class B is already TERMINAL (cancelled/failed). Only a COMPLETED
		// closure changes anything for it — the out-of-band delivery this arm
		// exists for. A not_planned/duplicate closure of an already-terminal item
		// would settle it to a state it is effectively already in, so it is not a
		// candidate and the guard-bypassing settle is never reached.
		if isClassB && target != campaign.ItemStateSucceeded {
			continue
		}
		candidates = append(candidates, issueClosedCandidate{item: it, target: target, stateReason: issue.StateReason})
	}

	// Autonomy refresh (#2355): fold the fresh tier of every fetched item through
	// SetCampaignItemAutonomy when it DIFFERS from the stored tier, so a relabelled
	// child (autonomy:low -> autonomy:medium) unblocks a campaign parked on
	// attend_human_led on the SAME poll. This runs off the labels the settle fetch
	// already read — no extra GitHub call. It is reported as `refreshedAny` so the
	// caller re-reads items and the rollup reflects the fresh tier.
	refreshedAny := s.refreshItemAutonomyFromIssues(ctx, c, items, fetched)

	// Phase 2 (in-memory, no further GitHub calls): settle every candidate. There
	// is NO depends_on gate here any more (#3563) — see the doc comment: the DAG
	// orders DISPATCH and a settle mints no run, so recognising a closure the
	// forge already recorded has nothing to order against. With the gate gone the
	// #1558 fixpoint loop is unnecessary too: a single pass settles every
	// candidate regardless of iteration order.
	settledAny := false
	for _, cand := range candidates {
		it := cand.item
		// The audit payload for either class. `state_reason` is the issue's REAL
		// reason (no longer hard-coded "completed"), `outcome` the settled state,
		// and `resolved_by` the durable marker now on the row. Class B
		// additionally carries the retained run_id — the distinguishing field of
		// the out-of-band-terminal arm, which a run-less class-A settle has none of.
		payload := map[string]any{
			"campaign_id":  c.ID.String(),
			"issue_ref":    it.IssueRef,
			"outcome":      string(cand.target),
			"settled_via":  "issue_closed",
			"state_reason": cand.stateReason,
			"resolved_by":  campaign.ResolvedByIssueClosed,
		}
		if it.State == campaign.ItemStateReplanning {
			// Replanning class (#5379): replanning -> succeeded/cancelled are
			// table edges, and SettleCampaignItemForClosedIssue admits a
			// replanning from-state, stamping resolved_by=issue_closed in the
			// same statement while RETAINING the rejected run's link
			// (provenance). Not SettleCampaignItemOutOfBand, which stays
			// terminal-only. AUDIT-FIRST: the campaign_issue_settled entry is
			// appended BEFORE the state change and is its durable record; an
			// append error leaves the item replanning for the next read, so no
			// settle ever lands unaudited. The entry is at-least-once: a settle
			// write failing after the append, or refused because a concurrent
			// write moved the item first, leaves the entry standing and the
			// next read may append again. The item row is authoritative
			// (docs/issue-comment-surfaces.md).
			if !campaign.ValidCampaignItemTransition(it.State, cand.target) {
				continue
			}
			payload["run_id"] = it.RunID.String()
			payload["prior_state"] = string(campaign.ItemStateReplanning)
			if err := s.appendCampaignAuditFirst(ctx, categoryCampaignIssueSettled, payload); err != nil {
				s.cfg.Logger.Warn("reconcile-on-read: audit-first append for replanning issue-closed settle failed; item left replanning",
					"campaign_id", c.ID.String(), "item_id", it.ID.String(), "error", err.Error())
				continue
			}
			if _, err := s.cfg.CampaignRepo.SettleCampaignItemForClosedIssue(ctx, it.ID, cand.target); err != nil {
				s.cfg.Logger.Warn("reconcile-on-read: replanning issue-closed settle failed after its audit entry; left for next read",
					"campaign_id", c.ID.String(), "item_id", it.ID.String(), "target", string(cand.target), "error", err.Error())
				continue
			}
			settledAny = true
			continue
		}
		if it.RunID != nil {
			// Class B (out-of-band terminal delivery, #2029): a cancelled/failed
			// item cannot go succeeded through the transition table (it refuses
			// every terminal from), so bypass the gate via
			// SettleCampaignItemOutOfBand, which retains the run link for
			// provenance and stamps the same resolved_by marker. run_id present is
			// what distinguishes this arm's audit.
			if _, err := s.cfg.CampaignRepo.SettleCampaignItemOutOfBand(ctx, it.ID); err != nil {
				s.cfg.Logger.Warn("reconcile-on-read: out-of-band terminal settle failed; left for next read",
					"campaign_id", c.ID.String(), "item_id", it.ID.String(), "error", err.Error())
				continue
			}
			payload["run_id"] = it.RunID.String()
		} else {
			// Class A (not-yet-run): the item is pending/blocked, so both target
			// edges are admitted by the transition table. A defensive re-check
			// keeps the arm honest; the write itself goes through
			// SettleCampaignItemForClosedIssue so the state and the resolved_by
			// marker land in ONE statement — there is no window in which a
			// cancelled item lacks its marker and is offered as Restartable.
			if !campaign.ValidCampaignItemTransition(it.State, cand.target) {
				continue
			}
			if _, err := s.cfg.CampaignRepo.SettleCampaignItemForClosedIssue(ctx, it.ID, cand.target); err != nil {
				s.cfg.Logger.Warn("reconcile-on-read: issue-closed settle failed; left for next read",
					"campaign_id", c.ID.String(), "item_id", it.ID.String(), "target", string(cand.target), "error", err.Error())
				continue
			}
		}
		settledAny = true
		s.emitCampaignAudit(ctx, categoryCampaignIssueSettled, payload)
	}
	// The pass CHANGED state (so the caller re-reads) when it settled an item OR
	// refreshed a tier (#2355).
	return settledAny || refreshedAny
}

// campaignAutonomyDefault resolves the repository conventions' autonomy
// default for c's repo (ADR-069 decision 4, #5316) — the tier an issue with no
// autonomy:* label, or an unrecognised one, resolves to. A conventions load
// error logs a Warn and reports ok=false: the caller then leaves undeclared
// items on their stored tier rather than writing a guessed default (a transient
// built-in medium could flip a low-default repo's items to the more permissive
// direction). A declared in-set label never needs this read.
func (s *Server) campaignAutonomyDefault(ctx context.Context, c *campaign.Campaign) (string, bool) {
	conv, err := conventionsLoader(ctx, c.Repo)
	if err != nil {
		s.cfg.Logger.Warn("autonomy refresh: load conventions failed; unlabelled items keep their stored tier",
			"campaign_id", c.ID.String(), "repo", c.Repo, "error", err.Error())
		return "", false
	}
	return s.conventionsAutonomyDefault(conv, c.Repo), true
}

// conventionsAutonomyDefault resolves conv's autonomy default tier and logs ONE
// WARN for the resolution when it ignored a `label_defaults.autonomy` value
// outside autonomy:low|medium|high (#5316), naming each ignored item type and
// value. Conventions validation admits such a value (it checks only the
// `autonomy:` prefix), so a mistyped human-led default ("autonomy:lows")
// would otherwise resolve to medium silently; this WARN is that accepted
// residual's signal. Both campaign paths resolve through it: assembly
// (resolveCampaignSource) and the reconcile-on-read refresh
// (campaignAutonomyDefault).
func (s *Server) conventionsAutonomyDefault(conv workmgmt.Conventions, repo string) string {
	tier, ignored := conv.DefaultAutonomyTier()
	if len(ignored) > 0 {
		pairs := make([]string, 0, len(ignored))
		for _, ig := range ignored {
			pairs = append(pairs, ig.ItemType+"="+ig.Value)
		}
		s.cfg.Logger.Warn("autonomy default: ignored a conventions label_defaults.autonomy value outside autonomy:low|medium|high; unlabelled items resolve to the remaining default",
			"repo", repo, "ignored", pairs, "resolved_default", tier)
	}
	return tier
}

// refreshItemAutonomyFromIssues folds the live autonomy:* tier of each fetched
// issue back onto its campaign item (#2355), so relabelling a child unblocks a
// campaign parked on attend_human_led without a rebuild. For every item present
// in `fetched` (the autonomy-relevant items settleIssueClosedItems' Phase 1 read
// exactly once), it resolves the issue's tier — a declared in-set autonomy:*
// label as-is, otherwise the repository conventions' default (ADR-069
// decision 4, #5316) — and ONLY when that tier DIFFERS from the stored tier
// calls SetCampaignItemAutonomy, emits a campaign_item_autonomy_refreshed
// audit, and reports changed. An unchanged tier performs NO write (the
// no-op-write guarantee). The conventions default is loaded at most once per
// pass and only when some fetched issue declares no in-set tier; when that load
// fails, those undeclared items are left unchanged (no write) while declared
// tiers still apply. It is BEST-EFFORT and NEVER fails the read: a
// SetCampaignItemAutonomy error logs and leaves the tier stale. Returns whether
// it refreshed anything.
func (s *Server) refreshItemAutonomyFromIssues(ctx context.Context, c *campaign.Campaign, items []*campaign.Item, fetched map[uuid.UUID]*githubclient.Issue) bool {
	refreshedAny := false
	defaultTier, defaultLoaded, defaultOK := "", false, false
	for _, it := range items {
		issue, ok := fetched[it.ID]
		if !ok {
			continue // not fetched (non-autonomy-relevant state, non issue:N ref, or a GetIssue error).
		}
		want, declared := workmgmt.DeclaredAutonomyTier(issue.Labels)
		if !declared {
			// Only DEFAULTING an absent or unrecognised label needs the
			// conventions read; resolve it once per pass.
			if !defaultLoaded {
				defaultTier, defaultOK = s.campaignAutonomyDefault(ctx, c)
				defaultLoaded = true
			}
			if !defaultOK {
				continue // conventions unavailable: leave the stored tier, no write.
			}
			want = workmgmt.ParseAutonomyLabel(issue.Labels, defaultTier)
		}
		// No-op-write guarantee: only a genuine tier change is persisted. want is
		// always in {low, medium, high}; the stored side is too, except a legacy
		// pre-#5316 '' row, which differs from every resolved tier and is
		// therefore re-resolved exactly once.
		if want == it.Autonomy {
			continue
		}
		// Capture the prior tier BEFORE the write: a repository that aliases the
		// item (the in-memory fake) would otherwise report from == to.
		from := it.Autonomy
		if _, err := s.cfg.CampaignRepo.SetCampaignItemAutonomy(ctx, it.ID, want); err != nil {
			s.cfg.Logger.Warn("reconcile-on-read: refresh item autonomy failed; tier left stale (read still succeeds)",
				"campaign_id", c.ID.String(), "item_id", it.ID.String(), "issue_ref", it.IssueRef,
				"from", from, "to", want, "error", err.Error())
			continue
		}
		s.emitCampaignAudit(ctx, categoryCampaignItemAutonomyRefreshed, map[string]any{
			"campaign_id": c.ID.String(),
			"issue_ref":   it.IssueRef,
			"from":        from,
			"to":          want,
		})
		refreshedAny = true
	}
	return refreshedAny
}

// refreshOneItemAutonomy re-reads the single named item's autonomy:* label from
// its GitHub issue and persists the fresh tier when it differs (#2355) — the
// targeted refresh the operator start verb runs so a relabel-then-start works
// without an intervening status poll. It returns the (possibly-updated) item and
// whether it changed the stored tier. A declared in-set autonomy:* label is
// applied as-is; an absent or unrecognised one resolves to the repository
// conventions' default (ADR-069 decision 4, #5316), loaded only in that case.
// BEST-EFFORT and FAIL-OPEN on every guard — GitHub unwired, a repo not in
// owner/name form, an installation-resolve error, a non issue:N ref, a GetIssue
// error, a conventions load error on an undeclared label, or a
// SetCampaignItemAutonomy error each leaves the item on its stored tier and
// reports changed=false, so the DAG gate runs exactly as it would today.
func (s *Server) refreshOneItemAutonomy(ctx context.Context, c *campaign.Campaign, item *campaign.Item) (*campaign.Item, bool) {
	if s.cfg.GitHub == nil {
		return item, false
	}
	owner, name, ok := splitRepoFullName(c.Repo)
	if !ok {
		return item, false
	}
	number, ok := parseIssueTriggerRef(item.IssueRef)
	if !ok {
		return item, false // a non issue:N ref (e.g. a Jira key) has no GitHub issue to read.
	}
	instID, err := s.cfg.GitHub.GetRepoInstallation(ctx, forge.RepoRef{Owner: owner, Name: name})
	if err != nil {
		s.cfg.Logger.Warn("start-verb autonomy refresh: resolve installation failed; item keeps stored tier",
			"campaign_id", c.ID.String(), "item_id", item.ID.String(), "error", err.Error())
		return item, false
	}
	scope := forge.FromGitHubInstallationID(instID)
	issue, err := s.cfg.GitHub.GetIssue(ctx, scope, forge.RepoRef{Owner: owner, Name: name}, number)
	if err != nil {
		s.cfg.Logger.Warn("start-verb autonomy refresh: get issue failed; item keeps stored tier",
			"campaign_id", c.ID.String(), "item_id", item.ID.String(), "issue_ref", item.IssueRef, "error", err.Error())
		return item, false
	}
	want, declared := workmgmt.DeclaredAutonomyTier(issue.Labels)
	if !declared {
		defaultTier, ok := s.campaignAutonomyDefault(ctx, c)
		if !ok {
			return item, false // conventions unavailable: keep the stored tier.
		}
		want = workmgmt.ParseAutonomyLabel(issue.Labels, defaultTier)
	}
	if want == item.Autonomy {
		return item, false
	}
	from := item.Autonomy // captured before the write (see refreshItemAutonomyFromIssues)
	updated, err := s.cfg.CampaignRepo.SetCampaignItemAutonomy(ctx, item.ID, want)
	if err != nil {
		s.cfg.Logger.Warn("start-verb autonomy refresh: persist tier failed; item keeps stored tier",
			"campaign_id", c.ID.String(), "item_id", item.ID.String(), "from", from, "to", want, "error", err.Error())
		return item, false
	}
	s.emitCampaignAudit(ctx, categoryCampaignItemAutonomyRefreshed, map[string]any{
		"campaign_id": c.ID.String(),
		"issue_ref":   item.IssueRef,
		"from":        from,
		"to":          want,
	})
	return updated, true
}

// deriveCampaignAfterChange re-derives the campaign state from its items and,
// when it differs and the transition is valid, transitions the campaign and
// emits a campaign_advanced marker. Best-effort and idempotent: a no-change
// derivation, an invalid transition, or a transition error emits nothing and
// never unwinds the caller. Shared by the operator-driven start (pending →
// running on first dispatch) and reconcile-on-read (running → succeeded/failed
// as items settle).
func (s *Server) deriveCampaignAfterChange(ctx context.Context, c *campaign.Campaign, items []*campaign.Item) {
	// Capture the pre-transition state: TransitionCampaign may mutate the shared
	// campaign pointer (the in-memory fake aliases it), so read prevState BEFORE
	// the write to keep the pending->running board sweep and the audit "from"
	// correct regardless of aliasing.
	prevState := c.State
	newState := campaign.DeriveState(items)
	if newState == prevState || !campaign.ValidCampaignTransition(prevState, newState) {
		return
	}
	if _, err := s.cfg.CampaignRepo.TransitionCampaign(ctx, c.ID, newState); err != nil {
		s.cfg.Logger.Warn("campaign derivation transition failed; left for next read",
			"campaign_id", c.ID.String(), "from", string(prevState), "to", string(newState), "error", err.Error())
		return
	}
	s.emitCampaignAudit(ctx, categoryCampaignAdvanced, map[string]any{
		"campaign_id": c.ID.String(),
		"from":        string(prevState),
		"to":          string(newState),
	})

	// On the pending -> running edge (#1816), sweep the campaign's still-queued
	// items onto the board's Up Next column via the campaign_started board hook.
	// The just-dispatched running item is naturally excluded (it is no longer
	// pending). Best-effort: each move is a no-op-or-log and never unwinds the
	// derivation the campaign already recorded. It runs DETACHED (#5266), so
	// the first item start never waits on per-item board round-trips.
	if prevState == campaign.StatePending && newState == campaign.StateRunning {
		s.sweepCampaignStartedBoardDetached(ctx, c, items)
	}
}

// campaignBoardSweepBudget bounds one detached campaign_started board sweep
// (#5266): every still-queued item's Up Next move, each a forge round-trip.
const campaignBoardSweepBudget = 5 * time.Minute

// sweepCampaignStartedBoardDetached moves the campaign's still-pending items
// onto the board's Up Next column (lifecycleCampaignStarted) on a goroutine
// tracked by bgCampaignBoardSweeps, on a context detached from the caller's
// cancellation and bounded by campaignBoardSweepBudget — the
// sweepRunBranchesDetached shape (#5266). The issue numbers and the campaign
// value are copied BEFORE spawning, so the goroutine never shares the caller's
// (possibly aliased, possibly mutated) pointers. A campaign with nothing to
// move spawns nothing.
func (s *Server) sweepCampaignStartedBoardDetached(parent context.Context, c *campaign.Campaign, items []*campaign.Item) {
	if c == nil {
		return
	}
	var numbers []int
	for _, it := range items {
		if it == nil || it.State != campaign.ItemStatePending {
			continue
		}
		number, ok := parseIssueTriggerRef(it.IssueRef)
		if !ok {
			continue // a non issue:N ref (e.g. a Jira key) has no GitHub issue to board.
		}
		numbers = append(numbers, number)
	}
	if len(numbers) == 0 {
		return
	}
	cp := *c
	s.bgCampaignBoardSweeps.Add(1)
	go func() {
		defer s.bgCampaignBoardSweeps.Done()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), campaignBoardSweepBudget)
		defer cancel()
		for _, number := range numbers {
			s.boardTransitionForCampaignItem(ctx, &cp, number, lifecycleCampaignStarted)
		}
	}()
}

// openCampaignForDriver opens a just-created campaign running on a deployment
// that runs the campaign driver (#5266), so the driver — which lists only
// running campaigns — starts its eligible items on its next tick without a
// hand-started first item. A campaign that is not pending is returned
// unchanged. On success it emits campaign_advanced {pending -> running} and
// spawns the detached campaign_started board sweep over the still-queued
// items (an item-list failure skips only the sweep). On a transition error it
// WARN-logs and returns the PENDING campaign, so the create's 201 body stays
// truthful and the create is never unwound; the campaign then opens on its
// first item start, as before #5266.
func (s *Server) openCampaignForDriver(ctx context.Context, created *campaign.Campaign) *campaign.Campaign {
	if created == nil || created.State != campaign.StatePending {
		return created
	}
	opened, err := s.cfg.CampaignRepo.TransitionCampaign(ctx, created.ID, campaign.StateRunning)
	if err != nil || opened == nil {
		errText := "nil campaign"
		if err != nil {
			errText = err.Error()
		}
		s.cfg.Logger.Warn("open campaign running at create failed; campaign left pending (its first item start opens it)",
			"campaign_id", created.ID.String(), "error", errText)
		return created
	}
	s.emitCampaignAudit(ctx, categoryCampaignAdvanced, map[string]any{
		"campaign_id": created.ID.String(),
		"from":        string(campaign.StatePending),
		"to":          string(campaign.StateRunning),
	})
	items, lerr := s.cfg.CampaignRepo.ListCampaignItemsForCampaign(ctx, created.ID)
	if lerr != nil {
		s.cfg.Logger.Warn("list items for the create-open board sweep failed; queued items keep their board column",
			"campaign_id", created.ID.String(), "error", lerr.Error())
		return opened
	}
	s.sweepCampaignStartedBoardDetached(ctx, opened, items)
	return opened
}

// recoveryDescendantListLimit bounds each ListRuns page fetching a run's
// recovery children. A resume/recovery fan-out at any single level is a
// handful of runs (a run is resumed a few times at most), so 100 is generous
// and never truncates a real lineage.
const recoveryDescendantListLimit = 100

// newestTerminalRecoveryDescendant transitively walks the recovery-child
// lineage rooted at failedRunID — runs carrying parent_run_id = an ancestor,
// the same lineage loadApprovedPlanForRun walks upward (#216) — and returns
// the newest terminal descendant by CreatedAt, or inFlight=true when ANY
// descendant is still non-terminal (a recovery in progress). Returns
// (nil, false) when the failed run has no recovery children at all — the
// caller then preserves today's direct failed settle.
//
// It is a BFS over the parent_run_id tree, cycle-guarded with a visited set so
// a corrupt parent_run_id cycle can't loop forever.
//
// The ParentRunID filter alone is NOT a discriminator (#2549):
// run.ChildParamsFrom sets ParentRunID for EVERY child kind, so a decomposition
// slice carries BOTH parent_run_id AND decomposed_from and is indistinguishable
// from a recovery under that filter. What makes this lineage recovery-only is
// the explicit DecomposedFrom == nil skip below — handleRecoverRun
// (server/recover.go, operator resume) and the CI-failure retry mint
// (webhook/dispatcher.go) both leave DecomposedFrom zero, while orchestrator
// fan-out sets it (#455). The skip buys two outcomes: a failed decomposition
// parent settles failed off ITSELF regardless of whichever slice sorts newest
// by CreatedAt, and a still-running slice is not read as an in-flight recovery
// so it cannot hang the campaign item running. The #1751 settle-off-the-
// recovery behavior is unchanged for the lineage that owns it.
//
// BEST-EFFORT: a ListRuns error logs and returns (nil, false) so reconcile
// never fails the read — the item then keeps today's failed settle.
func (s *Server) newestTerminalRecoveryDescendant(ctx context.Context, failedRunID uuid.UUID) (*run.Run, bool) {
	if s.cfg.RunRepo == nil {
		return nil, false
	}
	visited := map[uuid.UUID]bool{failedRunID: true}
	queue := []uuid.UUID{failedRunID}
	var newest *run.Run
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		children, err := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{
			ParentRunID: &parent,
			Limit:       recoveryDescendantListLimit,
		})
		if err != nil {
			s.cfg.Logger.Warn("reconcile-on-read: list recovery children failed; treating failed run as having no recovery lineage",
				"parent_run_id", parent.String(), "error", err.Error())
			return nil, false
		}
		for _, child := range children {
			if visited[child.ID] {
				continue
			}
			visited[child.ID] = true
			// The discriminator (#2549): a decomposition slice carries
			// parent_run_id like every other child, so the filter above
			// returns it — but it is neither a settle candidate nor an
			// in-flight signal, and its own subtree (e.g. a resume OF a
			// slice) is not this run's recovery lineage either, so it is
			// not enqueued. Marking it visited first keeps the cycle
			// guard total over the parent_run_id graph.
			if child.DecomposedFrom != nil {
				continue
			}
			// Any non-terminal descendant means a recovery is still in flight;
			// leave the item running for a later read rather than settling it.
			if !child.State.IsTerminal() {
				return nil, true
			}
			if newest == nil || child.CreatedAt.After(newest.CreatedAt) {
				newest = child
			}
			queue = append(queue, child.ID)
		}
	}
	return newest, false
}

// mapRunTerminalToItemState maps a terminal run state to the campaign item's
// terminal state (ok=false for a non-terminal or unmapped state). It replicates
// campaigndriver.mapRunTerminalToItem rather than importing the driver package
// (an unusual server → driver import edge); the run enum's terminal set is
// exactly {succeeded, failed, cancelled}.
func mapRunTerminalToItemState(st run.State) (campaign.ItemState, bool) {
	switch st {
	case run.StateSucceeded:
		return campaign.ItemStateSucceeded, true
	case run.StateFailed:
		return campaign.ItemStateFailed, true
	case run.StateCancelled:
		return campaign.ItemStateCancelled, true
	default:
		return "", false
	}
}

// emitCampaignAudit appends one campaign-level audit entry on the global chain,
// mirroring the campaigndriver emit posture. Best-effort: a nil AuditRepo, a
// marshal error, or an append error logs and never unwinds the transition it
// records.
// appendCampaignAuditFirst appends a campaign audit entry and RETURNS the
// append error, for an audit-first caller that must not change state unless its
// record landed (the replanning issue-closed settle, #5379). Unlike
// emitCampaignAudit it never swallows a failure. An unwired AuditRepo is a nil
// no-op, exactly as for emitCampaignAudit.
func (s *Server) appendCampaignAuditFirst(ctx context.Context, category string, payload map[string]any) error {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal campaign audit payload: %w", err)
	}
	systemKind := audit.ActorSystem
	_, err = s.cfg.AuditRepo.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(),
		Category:  category,
		ActorKind: &systemKind,
		Payload:   body,
		AccountID: identityAccountID(ctx),
	})
	return err
}

func (s *Server) emitCampaignAudit(ctx context.Context, category string, payload map[string]any) {
	if s.cfg.AuditRepo == nil {
		return
	}
	body, err := json.Marshal(payload)
	if err != nil {
		s.cfg.Logger.Warn("marshal campaign audit payload failed",
			"category", category, "error", err.Error())
		return
	}
	systemKind := audit.ActorSystem
	if _, err := s.cfg.AuditRepo.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(),
		Category:  category,
		ActorKind: &systemKind,
		Payload:   body,
		// Every emit site is request-triggered (create/restart handlers and
		// the reconcile-on-read settle paths), so the caller's Identity is the
		// account source (ADR-057 / #1828); for a tenanted campaign
		// enforceCampaignAccount has already pinned it to the campaign's own
		// account before any of these paths run.
		AccountID: identityAccountID(ctx),
	}); err != nil {
		s.cfg.Logger.Warn("append campaign audit entry failed",
			"category", category, "error", err.Error())
	}
}
