package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/delegation"
	"github.com/kuhlman-labs/fishhawk/backend/internal/drive"
	"github.com/kuhlman-labs/fishhawk/backend/internal/escalation"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/securityscan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// identityAccountID maps the caller's resolved Identity.AccountID onto the
// run-less audit chain's tenant partition pointer (ADR-057 / #1828): the
// parsed account UUID, or nil — the untenanted NULL partition — when the
// identity carries no account binding (anonymous callers, bearer tokens
// before E44.5, sessions whose account is gone). An unparsable value (never
// produced by the auth middleware, which stores UUID strings from the
// sessions/accounts rows) also degrades to nil rather than failing the
// audit write it feeds.
func identityAccountID(ctx context.Context) *uuid.UUID {
	acct := IdentityFrom(ctx).AccountID
	if acct == "" {
		return nil
	}
	u, err := uuid.Parse(acct)
	if err != nil {
		return nil
	}
	return &u
}

// runResponse is the JSON shape POST /v0/runs and GET /v0/runs/{id}
// return. Field names + types match docs/api/v0.openapi.yaml's
// `Run` schema exactly so there's never a translation step between
// the OpenAPI doc and the wire format.
// runCapabilities is the per-deployment capability block on the single-run
// read (#3628). ProductFeedbackProviders is the registered feedback-provider
// id set — the same set the product-report 501 reports as `registered`.
//
// The inner key carries NO omitempty and the handler normalizes a nil return
// to an empty slice, DELIBERATELY: encoding/json marshals a nil slice as null
// and omitempty ELIDES an empty one, and the three-state contract on
// runResponse.Capabilities depends on a literal `[]` reaching the wire to mean
// "positively none". Adding omitempty here silently collapses "positively
// none" into "undecidable" (runs_get_test.go's raw-body assertion is what
// catches that; a decoded-struct assertion would not).
//
// SliceIntegration (#4165) is the decomposed-parent slice-integration
// authority: orchestrator.SliceIntegrationUnavailable evaluated on the run row
// this read loaded — the EXACT predicate guardDecomposedParentAcceptance (the
// host-dispatch marker and acceptance-admission guard) stands down on — so the
// MCP read side decides "no integration authority" by the server gate's own
// predicate instead of inferring it. It is ALWAYS set by handleGetRun and the
// key carries NO omitempty, DELIBERATELY: a consumer reads a block lacking the
// key as an older backend (undecidable, fall back to the inference), so the
// key's presence is what says "positively decided". Meaningful only for a
// decomposed parent; every other run reports the deployment-and-row value
// with nothing reading it.
type runCapabilities struct {
	ProductFeedbackProviders []string             `json:"product_feedback_providers"`
	SliceIntegration         *runSliceIntegration `json:"slice_integration"`
}

// runSliceIntegration is runCapabilities.SliceIntegration's shape (#4165).
// Available is true exactly when orchestrator.SliceIntegrationUnavailable
// reports "" — it carries NO omitempty so a `false` reaches the wire rather
// than collapsing into an absent key. Reason is the predicate's non-empty
// reason ("GitHub not configured", "run has no installation_id"), present only
// when Available is false. The MCP client mirror decodes it; the json tags
// MUST byte-match their counterparts.
type runSliceIntegration struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

type runResponse struct {
	ID            uuid.UUID `json:"id"`
	Repo          string    `json:"repo"`
	WorkflowID    string    `json:"workflow_id"`
	WorkflowSHA   string    `json:"workflow_sha"`
	TriggerSource string    `json:"trigger_source"`
	TriggerRef    *string   `json:"trigger_ref"`
	State         string    `json:"state"`
	// ParentRunID and DecomposedFrom are the run's lineage links. Each is
	// SERIALIZED ONLY WHEN the request's direct-GET predicate admits its
	// target run (runLineageViewer, #6201): THREE states — absent means no
	// link, an id means a link the caller could GET directly, and the
	// matching *Redacted flag means a link whose target is outside the
	// caller's visibility (a rejected, missing or undecidable target; the id
	// is omitted). The MCP and CLI client mirrors decode both flags; the
	// json tags MUST byte-match their counterparts.
	ParentRunID            *uuid.UUID `json:"parent_run_id,omitempty"`
	DecomposedFrom         *uuid.UUID `json:"decomposed_from,omitempty"`
	ParentRunIDRedacted    bool       `json:"parent_run_id_redacted,omitempty"`
	DecomposedFromRedacted bool       `json:"decomposed_from_redacted,omitempty"`
	// SliceIndex is the decomposed child's 0-based sub_plan position
	// (E24.1 / #1141), persisted since migration 0034 but only surfaced now
	// (E48.99 / #2546). Set for a fan-out child, omitted (omitempty, a *int so
	// slice 0 is not dropped by a zero-value elision) for every non-child run.
	// Pure projection off the run row in toRunResponse, so it appears on BOTH
	// GET /v0/runs/{id} and the list endpoint. The MCP client mirror decodes
	// it; the json tag MUST byte-match its counterpart.
	SliceIndex *int `json:"slice_index,omitempty"`
	// SliceDependsOn is the decomposed child's declared dependency slice
	// indices, resolved from the parent's approved plan
	// (decomposition.sub_plans[slice_index].depends_on) — the same authority
	// the host-dispatch wave-order guard reads (E48.99 / #2546). Populated by
	// handleGetRun ONLY (the single-run-read, best-effort posture shared with
	// Concerns / DerivedStatus / Delegation): the list endpoint deliberately
	// never pays the per-row plan load, so there is no N+1. Omitted when the
	// run is not a resolvable fan-out child, when the slice declares no
	// dependencies, or best-effort when the plan resolve fails, and WITHHELD
	// when decomposed_from is redacted (#6201: it is read from the parent's
	// plan). The MCP client mirror decodes it; the json tag MUST byte-match
	// its counterpart.
	SliceDependsOn []int `json:"slice_depends_on,omitempty"`
	// UpstreamRunID echoes the run's deploy-gate cross-run reference
	// (E23.11 / #1417): the upstream feature_change run whose ci_green /
	// review_merged a standalone deploy-only release run's required_upstream
	// gate evaluates. Omitted when nil (appended-deploy / non-deploy runs).
	// DISTINCT from parent_run_id (#216).
	UpstreamRunID      *uuid.UUID `json:"upstream_run_id,omitempty"`
	PullRequestURL     *string    `json:"pull_request_url,omitempty"`
	RetryAttempt       int        `json:"retry_attempt"`
	MaxRetriesSnapshot int        `json:"max_retries_snapshot"`
	RunnerKind         string     `json:"runner_kind"`
	// Forge is the run's canonical forge id (`github` | `gitlab`), derived
	// from the run row by runForge (E45.46 / #3463): gitlab_ci runner_kind
	// OR a `gitlab:`-schemed installation_ref reads as gitlab, everything
	// else — including the pre-0076 nil ref — as github. ALWAYS present, on
	// both GET /v0/runs/{id} and the list endpoint, so a spawn-side consumer
	// never has to guess. The MCP / CLI client mirrors decode it; the json
	// tag MUST byte-match its counterparts.
	Forge string `json:"forge"`
	// ForgeBaseURL is a gitlab run's instance root, resolved at READ time on
	// GET /v0/runs/{id} ONLY: the installation row's forge_base_url, else the
	// deployment default (FISHHAWKD_GITLAB_BASE_URL), else OMITTED. The list
	// endpoint deliberately never sets it (no per-row registry read), which
	// is exactly the asymmetry the spawn-side helper relies on to insist on
	// a single-run read. Omitted on every github run.
	ForgeBaseURL string `json:"forge_base_url,omitempty"`
	// DefaultBranch is the run's repository base branch resolved from the
	// forge default_branch through the shared defaultbranch resolver
	// (#4660), on GET /v0/runs/{id} ONLY. DefaultBranchUnresolvedReason is
	// the named defaultbranch.Reason when that read failed. Exactly one of
	// the two is set on the single-run read, and a failed read never fails
	// the GET. The list endpoint deliberately sets neither: a list read over
	// N rows would pay up to N forge reads, each capped by the resolver's
	// lookup timeout.
	DefaultBranch                 string `json:"default_branch,omitempty"`
	DefaultBranchUnresolvedReason string `json:"default_branch_unresolved_reason,omitempty"`
	// Capabilities reports what THIS DEPLOYMENT can serve for the run, so a
	// consumer never recommends a verb the backend would refuse (#3628). Like
	// forge_base_url it is populated on the SINGLE-run read ONLY (handleGetRun);
	// the list endpoint deliberately never sets it, keeping its no-per-row-read
	// posture — and that asymmetry is part of the contract, not an oversight.
	//
	// THREE states, all load-bearing: the block ABSENT means UNDECIDABLE (an
	// older backend, or a Run read off the list endpoint); PRESENT with an
	// EMPTY product_feedback_providers means POSITIVELY no feedback provider is
	// registered; PRESENT and non-empty means one is. A consumer must fail OPEN
	// on absent, never read it as "unavailable".
	//
	// The block's second member, slice_integration (#4165), is the
	// decomposed-parent acceptance gate's own slice-integration-authority
	// predicate (orchestrator.SliceIntegrationUnavailable). Its key ABSENT
	// inside a present block is likewise undecidable (an older backend).
	Capabilities *runCapabilities `json:"capabilities,omitempty"`
	// RunnerKindResolved echoes whether RunnerKind has been LOCKED by the
	// run's first signed runner self-report (#1346/#1348). Always emitted
	// (false for legacy / un-resolved rows), matching drive / cost_usd_total
	// / resolved_model. The host-dispatch guardrail (#1355) reads this lock
	// flag to engage only against an already-resolved conflicting kind.
	RunnerKindResolved bool `json:"runner_kind_resolved"`
	// Drive echoes the run's persisted drive-mode flag (#1023).
	// Always emitted; false for legacy rows (migration 0031).
	Drive        bool                 `json:"drive"`
	IssueContext *issueContextPayload `json:"issue_context,omitempty"`
	// CostUSDTotal is the rolled estimated USD cost of the run's model
	// usage from signed manifest token counts (#649). Always emitted (0
	// for legacy rows that predate the rollup).
	CostUSDTotal float64 `json:"cost_usd_total"`
	// ResolvedModel pins the agent model id the run executed under
	// (#649). Always emitted (empty string for legacy/unstamped runs).
	ResolvedModel string `json:"resolved_model"`
	// WorkingDir echoes the run's bound local checkout (E66.42 / #2482):
	// the directory the run's local stages execute in, bound once at
	// start_run and inherited by every later runner-spawning verb. Omitted
	// (omitempty) for a run with no binding — a github_actions run, or a
	// legacy row that predates the column. The MCP client mirror decodes
	// this field; the json tag MUST byte-match its counterpart.
	WorkingDir string `json:"working_dir,omitempty"`
	// PredictedRuntimeMinutes echoes the approved plan's
	// predicted_runtime_minutes, stamped onto the run row at plan approval
	// (E48.62 / #2489). Omitted (omitempty) when unstamped: a legacy row, or
	// a run whose plan has not been approved yet. Advisory — the MCP surface
	// derives its advertised stage-wait poll cadence from it and nothing
	// gates on it. The MCP client mirror decodes this field; the json tag
	// MUST byte-match its counterpart or the cadence silently degrades to the
	// elapsed-based fallback with no error.
	PredictedRuntimeMinutes int `json:"predicted_runtime_minutes,omitempty"`
	// RequiresCharter is the run's persisted grooming determination (E54.13
	// / #2806, migration 0082), read-only: true when the workflow this run
	// was minted from produces a grooming_report (so its plan prompt must
	// carry a charter), false when it does not. Omitted (omitempty on the
	// pointer, so an explicit false still renders) when the row carries NO
	// persisted determination — a row minted before the column existed, or
	// a child inheriting nil from such a parent — in which case the
	// prompt-serve path derives it from the cached spec and refuses
	// (grooming_workflow_spec_unreadable) when that spec is undecidable.
	// Surfaced so an operator can see which fact decided a refusal.
	RequiresCharter *bool `json:"requires_charter,omitempty"`
	// DocumentBaseCommit is the run-admission document base commit (E55.7 /
	// #3746, migration 0091), read-only: the lowercase 40-hex commit captured
	// at run admission that this run's run-admission document declarations
	// (repodoc.BaseSourceRunAdmission) are resolved at, inherited verbatim by
	// retry / recovery / decomposition children. Omitted (omitempty on the
	// pointer) when no commit was recorded — a legacy row, a deployment with
	// no document seam, or a degraded capture — in which case those
	// declarations are WITHHELD at prompt serve with a named degradation
	// rather than read at a mutable ref. Surfaced so an operator can see which
	// commit a run's declared documents come from.
	DocumentBaseCommit *string `json:"document_base_commit,omitempty"`
	// AutoDispatch echoes the run's ADR-104 Q3 host-dispatcher mark (E88.2 /
	// #4526, migration 0116): true when the run's starter (the campaign
	// driver, or an operator's POST /v0/runs opt-in) marked it for
	// `fishhawk-mcp host-dispatch`, or when it was minted from a marked
	// parent. Omitted (omitempty) for an unmarked run. The MCP client mirror
	// decodes this field; the json tag MUST byte-match its counterpart.
	AutoDispatch bool `json:"auto_dispatch,omitempty"`
	// CampaignLink is the run's campaign membership and state, served ONLY
	// when GET /v0/runs/{id} is called with include=campaign_link (E88.2 /
	// #4526). Nil (omitted) on every other read, so a read without the include
	// is byte-identical and costs no extra query.
	CampaignLink *campaignLinkPayload `json:"campaign_link,omitempty"`
	// DispatchBudget is the host dispatcher's blocking-budget verdict, served
	// ONLY when GET /v0/runs/{id} is called with include=dispatch_budget
	// (ADR-030 Amendment A1 / #5473). Nil (omitted) on every other read. The
	// MCP client mirror decodes this block; the json tags MUST byte-match.
	DispatchBudget *dispatchBudgetPayload `json:"dispatch_budget,omitempty"`
	// BudgetOverrideBinding reports whether an override-admitted run's
	// dispatch exemption (run_budget_override_bound) was recorded. Set ONLY on
	// the 201 of POST /v0/runs and POST /v0/runs/{id}/recover when the run was
	// admitted past an exhausted blocking budget; nil (omitted) on every other
	// response, including a replayed create.
	BudgetOverrideBinding *budgetOverrideBindingStatus `json:"budget_override_binding,omitempty"`
	// DispatchHold is the run's EFFECTIVE operator dispatch hold (E110.50 /
	// #5486): its own, or the nearest held DecomposedFrom / ParentRunID
	// ancestor's (inherited true). Served on the single-run read of a
	// non-terminal run only; omitted when not held. DispatchHoldUnavailable
	// reports that the hold read failed, so held, not held and unknown stay
	// three states. Best-effort: the marker re-checks fail closed. The MCP
	// client mirror decodes both; the json tags MUST byte-match.
	DispatchHold            *runDispatchHoldPayload `json:"dispatch_hold,omitempty"`
	DispatchHoldUnavailable bool                    `json:"dispatch_hold_unavailable,omitempty"`
	// AllStop is the repository all stop binding the run (ADR-151 D5,
	// E116.1 / #5710; repository_all_stop.go): every stop the admission read
	// for the run's account and repo returns, under the caller-aware render
	// (no prose for an anonymous or run-bound caller, or for a stop in
	// another tenanted partition). Served on the single-run read of a
	// non-terminal run only; omitted when no stop binds. AllStopUnavailable
	// reports that the read failed, so stopped, not stopped and unknown stay
	// three states. Best-effort: every admission point re-checks fail
	// closed. The MCP client mirror decodes both; the json tags MUST
	// byte-match.
	AllStop            *allStopBlock `json:"all_stop,omitempty"`
	AllStopUnavailable bool          `json:"all_stop_unavailable,omitempty"`
	CreatedAt          time.Time     `json:"created_at"`
	UpdatedAt          time.Time     `json:"updated_at"`
	// Concerns is the run's OPEN review-concern summary (#964): count,
	// per-state breakdown, and the stable IDs fishhawk_fixup_stage's
	// concern_ids addressing needs. Populated by handleGetRun ONLY —
	// toRunResponse never sets it, so the list endpoint stays free of a
	// per-row concern query (N+1). Present even for zero open concerns
	// if the store read succeeded. ByState counts the displayed states.
	Concerns *runConcernsPayload `json:"concerns,omitempty"`
	// Single-run read only. Routes remain visible without a concern store.
	fixupReadView
	// DerivedStatus is the presentation-only drive-mode status (#1023):
	// "awaiting_merge" while a non-terminal drive run with an open PR has
	// a checks_green_awaiting_merge auto-advance as its latest recorded
	// transition, or "ci_failed" (#1045) when its negative mirror — a
	// ci_failed stamp — is the latest, or "ci_cancelled" (#4706) when a
	// ci_cancelled stamp (a required check cancelled/stale at the run's
	// current recorded head) is the latest. Never a persisted run.State — the state machine in
	// run/transition.go is untouched. Populated by handleGetRun ONLY
	// (distilled from run_auto_advanced audit entries, same single-read
	// posture as Concerns); omitted everywhere else.
	DerivedStatus string `json:"derived_status,omitempty"`
	// NextAction is the distilled operator next step from the most
	// recent run_auto_advanced audit entry (#1023): what (if anything)
	// the drive run is waiting on the operator for. Populated by
	// handleGetRun ONLY; omitted on non-drive runs, terminal runs, and
	// when the latest auto-advance carries no next action.
	NextAction *runNextActionPayload `json:"next_action,omitempty"`
	// AutoAdvanced lists the run's auto-advanced (or parked-with-next-
	// action) transitions distilled from run_auto_advanced audit entries
	// (#1023), oldest first. Populated by handleGetRun ONLY; omitted
	// when no drive transitions were recorded.
	AutoAdvanced []runAutoAdvancePayload `json:"auto_advanced,omitempty"`
	// Delegation is the evaluated operator_agent delegation surface
	// (ADR-040 / #1026): per-knob condition evaluations plus the
	// must_page_human list, so the operator agent never re-derives a
	// condition client-side. Populated by handleGetRun ONLY (same
	// single-read posture as Concerns); omitted when the run's cached
	// workflow spec declares no effective operator_agent block
	// (fail-closed — today's responses byte-identical), on terminal
	// runs, and best-effort on any evaluation failure.
	Delegation *runDelegationPayload `json:"delegation,omitempty"`
	// LineageComplete is the run's lineage-completion signal (E22.X /
	// #1137): true when the lineage-root run (a decomposed child's
	// parent, else the run itself) is terminal AND every decomposed
	// child of that root is terminal. The local-loop runner's worktree
	// sweep reads it to reclaim a terminal lineage's shared worktree at
	// the next provision. Populated by handleGetRun ONLY (a per-run
	// child-graph query, same single-read posture as Concerns); a
	// pointer so omitempty omits it on the list endpoint and whenever
	// the graph can't be read (no run repo / read failure), while still
	// distinguishing a computed false from absent.
	LineageComplete *bool `json:"lineage_complete,omitempty"`
	// FixupModel is the model the run's most-recent fix-up pass ran under
	// (#1164), distilled from the newest stage_fixup_triggered audit entry's
	// pinned fixup_model / fixup_model_source / pass_ordinal. Populated by
	// handleGetRun ONLY (a single audit read, same posture as Concerns) —
	// toRunResponse never sets it, so the list endpoint stays free of the
	// extra read. Omitted when the run has had no fix-up (or the pin predates
	// #1164).
	FixupModel *runFixupModelPayload `json:"fixup_model,omitempty"`
	// SecurityFindings is the run's unresolved high-severity code-scanning
	// (CodeQL/SAST) findings on the implement diff (#1096), distilled from
	// the newest implement_security_findings audit entry (the webhook ingest
	// records ONE idempotent entry per scan, floored on the latest fix-up, so
	// the newest entry reflects the current scan state). Populated by
	// handleGetRun ONLY (a single audit read, same posture as Concerns) — so
	// the list endpoint stays free of the extra read. A SEPARATE signal from
	// Concerns: a finding here is held by its own merge gate and routed to
	// its own fix-up pass. Omitted when the run has no findings (no scan yet,
	// a clean scan, or a clean re-scan after a fix-up cleared them).
	SecurityFindings []securityFindingPayload `json:"security_findings,omitempty"`
	// LiveValidation is the run's pending operator live-validation walk (#2045,
	// E48.35): the count of requires_live_validation acceptance criteria awaiting
	// an operator live check, plus the filed walk ref (or a file-manually signal
	// when the walk filing failed or is incomplete). Distilled from the newest
	// live_validation walk marker. Populated by handleGetRun ONLY (a single audit
	// read, same posture as Concerns / SecurityFindings) — so the list endpoint
	// stays free of the extra read. Omitted (nil) when the run's approved plan
	// carried no marked criterion (no marker recorded).
	LiveValidation *runLiveValidationPayload `json:"live_validation,omitempty"`
	// ReviewHeadMismatch is the run's un-superseded stale-review signal (#3655):
	// the newest review_head_mismatch audit entry — the open implement-review
	// round judged a tree the PR does not carry. Same distillation as the gate
	// view (reviewHeadMismatchForRun) so next_actions has a source. Populated by
	// handleGetRun ONLY (same posture as LiveValidation); omitted (nil) when no
	// un-superseded mismatch was recorded or the read fails.
	ReviewHeadMismatch *gateViewReviewHeadMismatch `json:"review_head_mismatch,omitempty"`
	// FanInVerifyUnavailable is the run's fail-open acceptance-hold signal
	// (#4792): a decomposed parent's acceptance stage was RELEASED with no
	// consolidated fan-in verify consulted (no_run_repo, forge_not_wired,
	// default_branch_unresolved, hook_not_wired or no_consolidated_pr). Distilled
	// from the newest fan_in_verify_unavailable audit row by
	// fanInVerifyUnavailableForRun. Populated by handleGetRun ONLY (same
	// posture as ReviewHeadMismatch) so the list endpoint stays free of the
	// extra read; omitted (nil) when no row was recorded or the read fails. It
	// is a signal, never a hold: the ADR-090 merge gate still applies.
	FanInVerifyUnavailable *runFanInVerifyUnavailablePayload `json:"fan_in_verify_unavailable,omitempty"`
	// WaiveProposals lists the run's PENDING agent waive proposals on open
	// server_check concerns (ADR-143 A1, #5229): live and bound to the current
	// recorded run head. A compact pointer list; the full agent-authored text
	// is on the gate view's waive_proposal block. Populated by handleGetRun
	// ONLY (same posture as FanInVerifyUnavailable), from the concern rows the
	// concerns block already read; omitted when none is pending, the concern
	// read failed, or the proposal read fails (best-effort, warn and omit).
	WaiveProposals []runWaiveProposalItem `json:"waive_proposals,omitempty"`
	// ReviewAuthority is the per-stage resolved review authority (E53.2 /
	// #2225): for each stage of the run's workflow that declares a reviewers
	// block, the resolved mode (advisory | gating | gateless) and its
	// provenance (declared | derived), so an operator reads the mode instead
	// of re-deriving it from the reviewer counts. Populated by handleGetRun
	// ONLY (same single-read posture as Concerns / Delegation — a pure
	// projection of the run's cached workflow spec, no repositories wired and
	// NOT suppressed for a terminal run). Omitted (nil) when the run carries
	// no cached spec, the spec fails to parse (warn-logged), the workflow is
	// missing from the cached spec, or the spec declares no reviewers block
	// anywhere — so a run whose spec declares none keeps a byte-identical
	// response.
	ReviewAuthority []runReviewAuthorityPayload `json:"review_authority,omitempty"`
	// Escalations is the run's fired per-path escalations (E53.4 / #2227):
	// which declarations matched this change and the STRICTEST requirement
	// they composed to, so an operator reads why a gate got stricter instead
	// of diffing the workflow against the plan by hand. Populated by
	// handleGetRun ONLY (same single-read posture as Concerns / Delegation).
	// Omitted (nil) when the run's workflow declares no escalations, when none
	// fired, or when the evaluation could not run — so a run on a workflow
	// declaring none keeps a byte-identical response.
	Escalations *runEscalationsPayload `json:"escalations,omitempty"`
	// Precedent is the bounded precedent block for the run's open human gate
	// (E75.4 / #3732) — the SAME block the gate view carries, from the same
	// helper (gatePrecedentFor), so the two surfaces cannot disagree.
	// DISPLAY-ONLY: never authority, never a gate input, never an agent input —
	// gatePrecedentFor omits it for a run-bound mcp:run: caller, so the rule-6
	// guarantee holds at this API read and not only at prompt render.
	// Populated by handleGetRun ONLY (same single-read posture as
	// LiveValidation / Escalations — the list endpoint gains no read). Omitted
	// (nil) for a run-bound identity, when no human gate is open, or when the
	// computation degrades.
	Precedent *gatePrecedentBlock `json:"precedent,omitempty"`
	// Divergence is the newest unanswered divergence question on the run
	// (E75.5 / #3733, ADR-082 decision (d)): a captain decision went against
	// clear precedent, and the captain may answer one_off or doctrine_change
	// via POST /v0/runs/{id}/divergence/{sequence}/answer. The SAME block the
	// gate view carries, from the same helper (openDivergenceFor). OPTIONAL
	// and DISPLAY-ONLY: nothing gates on it. Populated by handleGetRun ONLY.
	// Omitted (nil) under the shipped default (divergence disabled — no read),
	// for a run-bound mcp:run: caller (ADR-082 rule 6), when no question is
	// open, or when a read fails.
	Divergence *divergenceQuestion `json:"divergence,omitempty"`
	// Permissions is the run's declared per-stage permissions/egress surface
	// (E53.5 / #2228): one entry per stage of the run's workflow that declares a
	// `permissions` or `egress` block. DECLARATION-ONLY — validated, audited and
	// surfaced but NOT enforced until E51 #2133; each entry carries an honest
	// per-entry `enforced` qualifier (true ONLY for an AGENT-executor acceptance
	// stage's network declaration, whose allow-list the runner's default-deny
	// egress proxy enforces today by constraining that agent's HTTP(S) egress;
	// false everywhere else — including a non-agent acceptance stage — and for
	// write/shell always).
	// Populated by handleGetRun ONLY (same single-read posture as Concerns /
	// Delegation — a pure projection of the run's cached workflow spec, not
	// suppressed on a terminal run). Omitted (nil) when the run carries no
	// cached spec, the spec fails to parse (warn-logged), the workflow is
	// missing, or no stage declares either block — so a run whose spec declares
	// none keeps a byte-identical response.
	Permissions []runStagePermissionsPayload `json:"permissions,omitempty"`
	// CompletionBlocked names the stage that is stopping a `running` run from
	// completing (E64.2 / #3083) and — load bearing — whether anything can move
	// it. Orchestrator.completeRun refuses to stamp a run `succeeded` while any
	// stage is non-terminal (the #968 guard); before this field the refusal was
	// invisible, so an operator watching a merged PR on a run stuck at `running`
	// had no way to learn WHICH stage held it or whether a verb existed.
	//
	// Populated by handleGetRun ONLY (the single-run read, same best-effort
	// posture as Concerns / DerivedStatus / SliceDependsOn — the list endpoint
	// never pays the per-row stage + audit reads). omitempty, so every run that
	// is not blocked keeps a byte-identical response.
	//
	// Recovery DISCRIMINATES rather than pointing at a verb and hoping, across a
	// closed THREE-value set: "reconcile-merge" when a pair-table-admissible
	// blocker sits on a run whose PR is observably merged (the sweep can move
	// it); "record-merge-observation" when such a blocker's PR merge has NOT
	// been observed yet but the run carries a resolvable PR URL (observe first,
	// then reconcile — E64.40 / #3151); and "none" otherwise, with Reason naming
	// the state. Pointing at a verb guaranteed to refuse is this issue's own
	// complaint about merge_run.
	CompletionBlocked *runCompletionBlockedPayload `json:"completion_blocked,omitempty"`
	// MergeCandidateQueue is the run's ACTIVE ADR-092 held-pass queue entry
	// (E83.85 / #4200): whether its merge-candidate verify pass is HELD behind
	// the base's live pass (with its 1-based position and the run holding the
	// line) or LIVE (holding the line itself, with its phase), and the head it
	// is anchored to. Populated by handleGetRun ONLY (one indexed store read,
	// same best-effort posture as Concerns / CompletionBlocked); omitted when
	// the queue is unwired, the run has no active entry (never queued, or its
	// entry settled), or the read fails (warn-logged, never a failed read).
	MergeCandidateQueue *runMergeCandidateQueuePayload `json:"merge_candidate_queue,omitempty"`
	// MergeQueueEjection is the run's UNRESOLVED merge-queue ejection
	// (ADR-093 D4, E87.6 / #4297): present only when the run's newest queue
	// row is ejected (so it has no active entry and has not re-entered),
	// with the reason, the derived next_step and remedy, and how it re-enters
	// (mergeQueueEjectionProjectionFor, the projection the merge-queue read's
	// ejections[] and the gate view carry). Populated by handleGetRun ONLY,
	// best-effort: omitted when the queue is unwired, the store lacks the
	// mergequeue.EjectionReader capability, or the read fails (warn-logged).
	MergeQueueEjection *mergeQueueEjectionView `json:"merge_queue_ejection,omitempty"`
	// MergeCandidateRerun is the ADVISORY verify-only re-run signal (E86.54 /
	// #4391): the run's newest merge-candidate verdict FAILED and nothing has
	// re-opened or rewritten the head since, so fishhawk_rebase_run_branch
	// rerun_failed_verify:true is a legal call — at the review gate, or
	// superseding a queued, never-dispatched ADR-090 D6 fix-up in place (then
	// queued_fixup_* name it). Built by mergeCandidateRerunSignalFor from the
	// verb's own eligibility predicate, so it never offers a call the verb would
	// refuse up front. Populated by handleGetRun ONLY, audit-first with no forge
	// call, best-effort (a read error warn-logs and omits the block).
	MergeCandidateRerun *runMergeCandidateRerunPayload `json:"merge_candidate_rerun,omitempty"`
	// MergeCandidateStaleness is the read-time staleness of an open
	// decomposed parent's consolidated PR head against its base tip (E85.4 /
	// #4147): fresh | stale | undetermined (a failed forge read is
	// undetermined, never fresh), with next_step fishhawk_rebase_run_branch on
	// stale. Populated by handleGetRun ONLY — the list endpoint never computes
	// it. Unlike merge_candidate_rerun it reads the forge: up to three GETs
	// per (run, chain-recorded head) per 60s cache entry once stored, each
	// computation under a 5s deadline, and only for a non-terminal decomposed
	// parent with a pull request; concurrent first misses may each read (no
	// singleflight). Best-effort: a children-list or chain-head read error
	// warn-logs and omits the block, never failing the read. See
	// mergeCandidateStalenessFor.
	MergeCandidateStaleness *mergeCandidateStalenessPayload `json:"merge_candidate_staleness,omitempty"`
	// MergeCandidatePass is the run's live merge-candidate verify pass
	// awaiting a runner (#5683): {stage_id, trigger_sequence, live_head}.
	// Populated by handleListRuns ONLY under include=merge_candidate_pass,
	// on running rows, best-effort (a per-row read error warn-logs and omits
	// the block); never on the single-run read.
	MergeCandidatePass *runMergeCandidatePassPayload `json:"merge_candidate_pass,omitempty"`
}

// runMergeCandidateQueuePayload is the ADR-092 queue entry projection shared by
// GET /v0/runs/{id} and the gate view (E83.85 / #4200). The MCP mirror
// (backend/internal/mcpserver/client.go RunMergeCandidateQueue) decodes it; the
// json tags MUST byte-match or a field silently decodes to its zero value.
type runMergeCandidateQueuePayload struct {
	// State is held or live (an entry in a terminal state is never surfaced).
	State string `json:"state"`
	// Phase is a live entry's LAST RECORDED step (ADR-093 D8, not a liveness
	// signal): admitted, advancing, verifying, passed, unverified, merging or
	// settling. Omitted while held. A recorded verifying is replaced by the
	// DERIVED phase of the pass stage (#5683, headOfLineWirePhaseFor) unless
	// the watch overlay would omit it.
	Phase string `json:"phase,omitempty"`
	// Position is the 1-based place among the base's held entries (FIFO by
	// eligibility time unless promoted). Omitted (0) for a live entry.
	Position int    `json:"position,omitempty"`
	Repo     string `json:"repo"`
	BaseRef  string `json:"base_ref"`
	// AnchoredHeadSHA is the PR head the entry's pass is anchored to; the
	// admission re-reads the PR and re-anchors before starting the pass.
	AnchoredHeadSHA string     `json:"anchored_head_sha"`
	AnchoredBaseSHA string     `json:"anchored_base_sha,omitempty"`
	EnqueuedAt      time.Time  `json:"enqueued_at"`
	AdmittedAt      *time.Time `json:"admitted_at,omitempty"`
	// LiveRunID is the run holding the base's line (this run when live).
	// Omitted when the base has no live entry.
	LiveRunID   string `json:"live_run_id,omitempty"`
	EjectReason string `json:"eject_reason,omitempty"`
	// Note is a constant-shape sentence naming what happens next.
	Note string `json:"note"`
	// MergeIntent is whether the operator's merge_run recorded merge intent
	// on the entry (ADR-093 D2, E87.4 / #4295): false for an entry the
	// ADR-092 rebase path enqueued. Always on the wire; MergeIntentAt is when
	// it was recorded, omitted without intent.
	MergeIntent   bool       `json:"merge_intent"`
	MergeIntentAt *time.Time `json:"merge_intent_at,omitempty"`
	// Promoted is whether an operator promote (ADR-093 D2) set the entry's
	// order key, so it sorts ahead of its enqueue time. Always on the wire.
	Promoted bool `json:"promoted"`
	// The ADR-112 R5 yield fields (mergeQueueYieldProjection, the same
	// projection the merge-queue read carries): on a YIELDED entry
	// yield_reason, the sanitised yield_detail, yielded_at and the derived
	// next_step; approval_wait_started_at whenever the episode's head-of-line
	// wait anchor is set. Omitted otherwise.
	YieldReason           string     `json:"yield_reason,omitempty"`
	YieldDetail           string     `json:"yield_detail,omitempty"`
	YieldedAt             *time.Time `json:"yielded_at,omitempty"`
	NextStep              string     `json:"next_step,omitempty"`
	ApprovalWaitStartedAt *time.Time `json:"approval_wait_started_at,omitempty"`
	// DispatchClaimOrphan labels a LIVE entry's crash-left queue dispatch
	// claim (ADR-109 A1, #4711): orphaned or orphaned_by_restart, the label
	// the merge-queue read's dispatch_claim.orphan carries
	// (mergeQueueDispatchClaimOrphan). Omitted for a held entry, with no or
	// an unlabelled claim, and when the claim or clock read fails (never a
	// failed run read or gate view).
	DispatchClaimOrphan string `json:"dispatch_claim_orphan,omitempty"`
	// The #5683 head-of-line projections (merge_candidate_pass.go): on a
	// live verifying entry, Phase above is the DERIVED phase (the watch
	// overlay's watchQueuePhase vocabulary) with verify_stage_id and the
	// verify_queue_* / verify_next_step fields; merge_refusal on a live
	// passed entry, for a caller headOfLineWireRefusalVisible admits.
	headOfLineWireFields
}

// The live-entry note's dispatch-claim orphan clauses (ADR-109, #4711/#4862),
// constant-shape. On a MERGING entry the next restart resume releases the
// claim when the PR reads open and unmerged, BEFORE the forge-approval fold
// (Amendment A2), so the merging clause is unconditional on approval. On any
// other phase (an orphan left on a non-merging entry before A2) the clauses
// stay CONDITIONAL on the fold: step 8, the backstop, releases the claim only
// in a decision whose fold approved, and a claimed entry never yields
// (ADR-109), so while the pull request lacks a qualifying approval the claim
// holds the head.
const (
	// mergeQueueNoteOrphanedMerging: orphaned on a merging entry (A2).
	mergeQueueNoteOrphanedMerging = "; its queue dispatch claim is orphaned (crash-left, ADR-109 A2) on a merging entry: the next restart resume releases it when the pull request reads open and unmerged, before the forge-approval fold, " +
		"then ordinary merge-on-pass waits for approval, yields or merges through the ordinary path"
	// mergeQueueNoteOrphanedAwaitingApproval: orphaned, and the entry's
	// approval-wait anchor is set (the fold did not approve).
	mergeQueueNoteOrphanedAwaitingApproval = "; its queue dispatch claim is orphaned (crash-left, ADR-109 A1) and the pull request still needs a qualifying forge approval at its current head: " +
		"the claim holds the head until that approval arrives (a claimed entry never yields), then the next merge-on-pass decision releases it and merges through the ordinary path"
	// mergeQueueNoteOrphaned: orphaned, approval not known to be missing.
	mergeQueueNoteOrphaned = "; its queue dispatch claim is orphaned (crash-left, ADR-109 A1): the next merge-on-pass decision whose forge-approval fold approves releases it and merges through the ordinary path; " +
		"if the pull request still needs a qualifying approval, the claim holds the head until it arrives"
	// mergeQueueNoteOrphanedByRestart: the operator re-arm.
	mergeQueueNoteOrphanedByRestart = "; its queue dispatch claim is dispatch_failed (orphaned_by_restart) and holds the line for the operator re-arm: confirm on the forge that the pull request did not merge, " +
		"then DELETE the run's dispatch_failed claim (backend/internal/mergequeue/README.md § \"Merge-dispatch ledger\"); no fishhawk_merge_run re-invoke is needed, the queue's next pump re-decides"
)

// mergeQueueOrphanNoteClause is the live note's clause for label, keyed on
// the entry's phase (merging: the resume releases it, A2) and, on any other
// phase, whether the approval-wait anchor is set; "" for no label.
func mergeQueueOrphanNoteClause(label string, phase mergequeue.Phase, approvalWaiting bool) string {
	switch label {
	case mergeQueueClaimOrphaned:
		if phase == mergequeue.PhaseMerging {
			return mergeQueueNoteOrphanedMerging
		}
		if approvalWaiting {
			return mergeQueueNoteOrphanedAwaitingApproval
		}
		return mergeQueueNoteOrphaned
	case mergeQueueClaimOrphanedByRestart:
		return mergeQueueNoteOrphanedByRestart
	}
	return ""
}

// mergeCandidateDispatchClaimOrphanFor labels the LIVE entry e's dispatch
// claim, best-effort: a claim read error warn-logs and returns "" (the field
// is omitted, the read never fails).
func (s *Server) mergeCandidateDispatchClaimOrphanFor(ctx context.Context, e mergequeue.Entry) string {
	claim, found, err := s.cfg.MergeQueue.MergeDispatch(ctx, e.RunID)
	if err != nil {
		s.cfg.Logger.Warn("merge queue: read the run's dispatch claim failed; omitting dispatch_claim_orphan",
			"run_id", e.RunID.String(), "error", err.Error())
		return ""
	}
	if !found {
		return ""
	}
	return mergeQueueDispatchClaimOrphanFor(claim, s.mergeQueueReadClock(ctx))
}

// Keep this conditional even on a clean sample. A trigger can race either GET.
const fixupReadApprovalAdvice = "First reread GET /v0/runs/{run_id}/gate-view for fixup_warning and fixup_routes. Queued or running fix-ups can move the head. Wait for any fix-up to settle, refresh and verify the PR head, then recheck the gate before approving. "

// mergeQueueYieldRemedy is the remedy prose for a yield's reason and
// next_step, built ONLY from the closed vocabulary (never from yield_detail,
// which is untrusted forge text). retry_after is reason-aware: the merge-gate
// yields (docs/adr/112 A3.1(b)/(c)) name the leg the re-probe waits on, and
// every forge_approval_* reason keeps the forge-read remedy. An unknown step
// reads as none, which no closed reason with another step reaches
// (TestMergeQueueYieldRemedy_TotalOverReasons).
func mergeQueueYieldRemedy(reason, nextStep string) string {
	switch nextStep {
	case forgeApprovalNextApprovePR:
		return "a reviewer the review gate admits, with write permission or higher, approves the pull request at its current head on the forge"
	case forgeApprovalNextDismissReview:
		return "the blocking CHANGES_REQUESTED review is dismissed (or its author approves) on the forge, and the pull request carries a qualifying approval"
	case mergeQueueYieldNextRetriggerCI:
		return "re-run the failed or cancelled checks with fishhawk_retrigger_ci; the check_run trigger or the periodic re-probe clears the yield once every required check passes, then the entry rejoins its original place"
	case forgeApprovalNextRetryAfter:
		switch reason {
		case mergeQueueYieldMergeChecksPending:
			return "nothing at the forge; required checks are pending, unreported or unreadable at the anchored head, so let them finish; the check_run trigger or the periodic re-probe clears the yield once every required check passes"
		case mergeQueueYieldMergeReviewPending:
			return "nothing at the forge; the implement-review round at the anchored head is still settling, so the periodic re-probe clears the yield once its verdicts land and every merge-gate leg passes"
		}
		return "nothing at the forge; the forge read was undetermined or truncated, so re-invoke fishhawk_merge_run to re-probe now or let the periodic re-probe retry"
	case forgeApprovalNextConfigureIdentityProvider:
		return "an operator configures the github identity provider the review gate's member_of requires (outside the MCP surface), then re-invokes fishhawk_merge_run"
	}
	return "nothing at the forge clears it (the forge cannot bind an approval to the head); merge outside the queue or change the review gate"
}

// mergeQueueYieldIsMergeGate reports whether reason is a merge-gate yield
// (docs/adr/112 A3.2: the eligibility legs, R3 row 1), keyed on the one
// reason-to-row mapping (mergeQueueYieldRow) so the remedy surfaces cannot
// drift from it.
func mergeQueueYieldIsMergeGate(reason string) bool {
	return mergeQueueYieldRow(reason) == mergeQueueYieldRowEligibility
}

// mergeCandidateQueuePayloadForCaller projects the run's active queue entry,
// or (nil, nil) when the queue is unwired or the run has no active entry. A
// store read error is returned for the caller's degrade (run read: omit; gate
// view: omit + a history_gaps entry). It applies the #5683 projections: a
// live verifying entry's derived phase and verify_* fields, and, when
// refusalVisible (headOfLineWireRefusalVisible), merge_refusal and the
// note's refusal clause.
func (s *Server) mergeCandidateQueuePayloadForCaller(ctx context.Context, runID uuid.UUID, refusalVisible bool) (*runMergeCandidateQueuePayload, error) {
	st, err := s.mergeCandidateQueueForRun(ctx, runID)
	if err != nil || st == nil {
		return nil, err
	}
	e := st.Entry
	out := &runMergeCandidateQueuePayload{
		State:           string(e.State),
		Phase:           string(e.Phase),
		Repo:            e.Repo,
		BaseRef:         e.BaseRef,
		AnchoredHeadSHA: e.AnchoredHeadSHA,
		AnchoredBaseSHA: e.AnchoredBaseSHA,
		EnqueuedAt:      e.EnqueuedAt,
		AdmittedAt:      e.AdmittedAt,
		EjectReason:     e.EjectReason,
		MergeIntent:     e.MergeIntentAt != nil,
		MergeIntentAt:   e.MergeIntentAt,
		Promoted:        e.Promoted(),
	}
	y := mergeQueueYieldProjectionFor(e)
	out.YieldReason, out.YieldDetail, out.YieldedAt, out.NextStep, out.ApprovalWaitStartedAt =
		y.Reason, y.Detail, y.YieldedAt, y.NextStep, y.ApprovalWaitStartedAt
	if st.LiveRunID != nil {
		out.LiveRunID = st.LiveRunID.String()
	}
	if e.State == mergequeue.StateHeld {
		out.Phase = ""
		out.Position = st.Position
		if e.Yielded() {
			// Built from the closed vocabulary only: yield_detail is carried
			// in its own sanitised field, never in the note.
			clears, trigger := "a re-probe finds a qualifying forge approval", "an approval at the anchored head"
			if mergeQueueYieldIsMergeGate(y.Reason) {
				// docs/adr/112 A3.4: a merge-gate yield clears only when every
				// merge-gate leg passes, never on an approval alone.
				clears, trigger = "a re-probe finds every merge-gate leg passing at the anchored head", "a completed required check run at the anchored head (the check_run trigger)"
			}
			out.Note = fmt.Sprintf("yielded %s at position %d on %s (ADR-112 R3): the merge queue skips this entry until %s and clears the marker, then it rejoins FIFO at its original enqueue time; next step %s: %s. The re-probe runs on the periodic sweep (about 1 minute, backing off) and at once on a fishhawk_merge_run re-invoke or %s", y.Reason, st.Position, e.BaseRef, clears, y.NextStep, mergeQueueYieldRemedy(y.Reason, y.NextStep), trigger)
			if y.NextStep == forgeApprovalNextApprovePR || y.NextStep == forgeApprovalNextDismissReview {
				out.Note = fixupReadApprovalAdvice + out.Note
			}
			return out, nil
		}
		holder := "no run (the next queue event admits it)"
		if out.LiveRunID != "" {
			holder = "run " + out.LiveRunID
		}
		out.Note = fmt.Sprintf("held at position %d on %s behind %s (ADR-092): no runner slot is used and admission is automatic when the line frees — the queue advances a behind branch, re-anchors and starts the pass; a stalled line self-heals on the periodic pump (about 1 minute), and fishhawk_rebase_run_branch pumps the base manually", st.Position, e.BaseRef, holder)
		return out, nil
	}
	out.DispatchClaimOrphan = s.mergeCandidateDispatchClaimOrphanFor(ctx, e)
	proj := s.headOfLineWireProject(ctx, e.RunID.String(), string(e.State), string(e.Phase), e.AnchoredHeadSHA, refusalVisible)
	out.Phase, out.headOfLineWireFields = proj.Phase, proj.Fields
	out.Note = "live: this run holds the " + e.BaseRef + " merge-candidate line (ADR-092) until its pull request merges, its pass fails or the run ends; phase " + out.Phase +
		mergeQueueOrphanNoteClause(out.DispatchClaimOrphan, e.Phase, e.ApprovalWaitStartedAt != nil) +
		headOfLineWireRefusalNoteClause(out.MergeRefusal)
	return out, nil
}

// runCompletionBlockedPayload is the completion-refusal projection on the wire
// (E64.2 / #3083). The MCP client mirror decodes it; the json tags MUST
// byte-match their counterparts (backend/internal/mcpserver/client.go's
// runCompletionBlocked) or the field silently decodes to nil — the #371-class
// hand-maintained-wire-mirror trap.
type runCompletionBlockedPayload struct {
	StageID    string `json:"stage_id"`
	StageType  string `json:"stage_type"`
	StageState string `json:"stage_state"`
	Reason     string `json:"reason"`
	Recovery   string `json:"recovery"`
}

// The three values of runCompletionBlockedPayload.Recovery. A closed set on
// purpose: an operator (or the MCP surface) branches on it, and a free-form
// hint would be unbranchable.
const (
	// completionBlockedRecoveryReconcileMerge — POST
	// /v0/runs/{run_id}/reconcile-merge will supersede this stage and let the
	// run complete (a merge-supersedable park whose PR merge is already on the
	// chain).
	completionBlockedRecoveryReconcileMerge = "reconcile-merge"
	// completionBlockedRecoveryRecordMergeObservation — the run's PR merge has
	// not been observed yet, so POST /v0/runs/{run_id}/record-merge-observation
	// records it off the forge FIRST; recovery then flips to reconcile-merge
	// (E64.40 / #3151). Emitted only when the blocker is admissible, the run
	// carries a PR URL that resolves under its forge family, and the chain
	// carries NO merge evidence.
	completionBlockedRecoveryRecordMergeObservation = "record-merge-observation"
	// completionBlockedRecoveryNone — no verb applies. Reason names the
	// state and says what the stage needs instead.
	completionBlockedRecoveryNone = "none"
)

// completionBlockedRecoveryVerbs is the closed recovery set above as a slice,
// built FROM the same constants so a value rename cannot desync the two
// (E45.88 / #3623). It exists so the drift the issue reports is machine-caught:
// every non-`none` value here names a REST verb an operator is told to call, and
// backend/internal/server/mcproute_test.go sweeps it against the LIVE MCP tool
// registry so a recovery verb with no reachable MCP tool is RED. A second guard
// in the same file derives the set from the EMISSION sites by go/ast and asserts
// two-directional equality with this slice, so a verb emitted but never listed
// here — which a sweep over a hand-maintained slice cannot see — is also RED.
var completionBlockedRecoveryVerbs = []string{
	completionBlockedRecoveryReconcileMerge,
	completionBlockedRecoveryRecordMergeObservation,
	completionBlockedRecoveryNone,
}

// runStagePermissionsPayload is one stage's declared permissions/egress on the
// wire (E53.5 / #2228). DECLARATION-ONLY. The Enforced flag is the HONEST
// per-entry qualifier (operator condition 3): a blanket enforced:false would LIE
// for the acceptance stage, whose network allow-list IS enforced today by the
// runner's default-deny egress proxy — so Enforced is true only for an
// AGENT-executor acceptance stage's network declaration (the proxy constrains
// that agent's egress; a non-agent acceptance stage runs no agent through it, so
// claiming enforced there would over-claim) and false everywhere else and for write/shell
// always. Note names E51 #2133 either way.
type runStagePermissionsPayload struct {
	StageID   string   `json:"stage_id"`
	StageType string   `json:"stage_type,omitempty"`
	Network   []string `json:"network,omitempty"`
	Write     []string `json:"write,omitempty"`
	Shell     string   `json:"shell,omitempty"`
	Enforced  bool     `json:"enforced"`
	Note      string   `json:"note"`
}

// stagePermissionsAuditPayload is the once-per-run stage_permissions_declared
// audit payload (E53.5 / #2228). Enforced is the FEATURE-level marker — the
// permissions block is declaration-only, so false — while EnforcementTrackedBy
// names the enforcement epic and each per-stage entry carries its own honest
// network-enforcement qualifier.
type stagePermissionsAuditPayload struct {
	Enforced             bool                         `json:"enforced"`
	EnforcementTrackedBy string                       `json:"enforcement_tracked_by"`
	Stages               []runStagePermissionsPayload `json:"stages"`
}

// runEscalationsPayload is the fired-escalation surface on the wire (E53.4 /
// #2227). Summary renders through escalation.RenderFired — the SAME helper the
// escalation_fired audit payload renders through — so the run read and the
// governance chain cannot describe one firing differently.
type runEscalationsPayload struct {
	Summary string                      `json:"summary"`
	Fired   []runEscalationFiredPayload `json:"fired"`
	Require runEscalationRequirePayload `json:"require"`
}

// runEscalationFiredPayload is one fired declaration: its index in the
// workflow's escalations list (the coordinate validation errors report at) and
// the criteria that matched.
type runEscalationFiredPayload struct {
	Index       int      `json:"index"`
	Paths       []string `json:"paths,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	ChangeKinds []string `json:"change_kind,omitempty"`
	Triggers    []string `json:"trigger,omitempty"`
}

// runEscalationRequirePayload is the COMPOSED requirement — max count, the
// de-duplicated membership CONJUNCTION, the strictest permission tier and the
// lowest autonomy ceiling.
type runEscalationRequirePayload struct {
	Count         *int     `json:"count,omitempty"`
	MemberOf      []string `json:"member_of,omitempty"`
	MinPermission string   `json:"min_permission,omitempty"`
	MaxAutonomy   string   `json:"max_autonomy,omitempty"`
}

// runReviewAuthorityPayload is one stage's resolved review authority on
// the wire (E53.2 / #2225). Kept distinct from the domain types so a
// resolver-shape change can't silently leak through the API surface. The
// json tags MUST byte-match the MCP mirror (RunReviewAuthority in
// backend/cmd/fishhawk-mcp/client.go) or the field decodes to nil there.
type runReviewAuthorityPayload struct {
	Stage     string `json:"stage"`
	StageType string `json:"stage_type"`
	Authority string `json:"authority"`
	Source    string `json:"source"`
}

// securityFindingPayload is one high-severity code-scanning finding on the
// wire (#1096). Kept distinct from securityscan.Finding so the audit payload
// shape (recorded by the webhook ingest) cannot silently leak fields through
// the API surface; the surfaced subset is what a reviewer/operator needs to
// locate and open the alert.
type securityFindingPayload struct {
	Number      int    `json:"number"`
	RuleID      string `json:"rule_id"`
	Description string `json:"description,omitempty"`
	Severity    string `json:"severity"`
	State       string `json:"state,omitempty"`
	Path        string `json:"path"`
	StartLine   int    `json:"start_line,omitempty"`
	HTMLURL     string `json:"html_url,omitempty"`
}

// securityFindingsAuditPayload is the cross-slice shape of the
// implement_security_findings audit entry the webhook ingest records
// (#1096) and the surfaces + merge gate read. The webhook marshals the
// high-severity findings intersecting the diff under "findings"; consumers
// decode only that key and tolerate any additional metadata fields the
// ingest may carry (head SHA, fix-up floor), so an additive payload change
// never breaks the surface.
type securityFindingsAuditPayload struct {
	Findings []securityscan.Finding `json:"findings"`
}

// runFixupModelPayload is the model a fix-up pass ran under on the wire
// (#1164): the source-tagged model plus the 1-based pass ordinal it was
// pinned on. Distinct from the audit payload shape so an audit-trail change
// can't silently leak through the API surface.
type runFixupModelPayload struct {
	Model       string `json:"model"`
	Source      string `json:"source"`
	PassOrdinal int    `json:"pass_ordinal"`
}

// runNextActionPayload mirrors drive.NextAction on the wire. Kept
// distinct from the domain type so a payload-shape change in the audit
// trail can't silently leak through the API surface.
type runNextActionPayload struct {
	Action string `json:"action"`
	Detail string `json:"detail,omitempty"`
	PRURL  string `json:"pr_url,omitempty"`
}

// runAutoAdvancePayload is one distilled drive transition: the rule
// that fired, the from/to edge it stamps, whether the mechanical rule
// parked instead of executing (runner_kind local dispatch), and when
// the audit entry landed.
type runAutoAdvancePayload struct {
	Rule      string    `json:"rule"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Parked    bool      `json:"parked,omitempty"`
	Timestamp time.Time `json:"ts"`
}

// runWaiveProposalItem is one pending waive proposal on the run read (ADR-143
// A1, #5229). It carries no agent-authored text: a client follows concern_id
// to the gate view's waive_proposal block for the reason and evidence.
type runWaiveProposalItem struct {
	ConcernID        string `json:"concern_id"`
	StageID          string `json:"stage_id,omitempty"`
	ProposalSequence int64  `json:"proposal_sequence"`
	ProposedBy       string `json:"proposed_by"`
	Judgement        string `json:"judgement"`
	HeadSHA          string `json:"head_sha"`
}

// waiveProposalsForRun distills the pending waive proposals over rows, ordered
// by proposal sequence. nil (field omitted) when none is pending or the read
// fails (warn-logged): a read failure never fails the run read.
func (s *Server) waiveProposalsForRun(ctx context.Context, runID uuid.UUID, rows []*concern.Concern) []runWaiveProposalItem {
	proposals, err := s.pendingWaiveProposals(ctx, runID, rows)
	if err != nil {
		s.cfg.Logger.Warn("read waive proposals failed; omitting waive_proposals",
			"run_id", runID.String(), "error", err.Error())
		return nil
	}
	if len(proposals) == 0 {
		return nil
	}
	out := make([]runWaiveProposalItem, 0, len(proposals))
	for _, p := range proposals {
		item := runWaiveProposalItem{
			ConcernID:        p.ConcernID.String(),
			ProposalSequence: p.Sequence,
			ProposedBy:       p.ProposedBy,
			Judgement:        p.Judgement,
			HeadSHA:          p.HeadSHA,
		}
		if p.StageID != nil {
			item.StageID = p.StageID.String()
		}
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProposalSequence < out[j].ProposalSequence })
	return out
}

// runConcernsPayload summarizes a run's OPEN review concerns (#964).
// Each item carries id/stage_kind/severity/category/state/has_suggested_patch
// plus a BOUNDED note-derived short_summary recognition label (at most 100
// bytes, one line; #2488) so one default get_run_status call maps each
// concern id to a recognisable defect. The gate view and the originating
// *_reviewed audit entry remain the surfaces for the full untruncated note.
//
// PRESENCE is authoritative (#3043): handleGetRun emits this block whenever
// the concern-store read SUCCEEDED — including a zero-open run (open:0,
// by_state:{}, items:[]). The field is left ABSENT only when the store is
// UNAVAILABLE (ConcernRepo unwired, or ListByRun errored — both
// warn-logged). So present == an authoritative store read; absent == the
// open set could not be read, NEVER "zero". The MCP review-action hint reads
// this distinction: a present block is the count authority, an absent block
// degrades it to the audit-derived fallback.
//
// The block ALSO reports how many implement-stage concerns a retry DISCARDED
// (superseded_implement, E45.83 / #3618) — the open set alone reads a discard
// as a settle.
type runConcernsPayload struct {
	Open    int                 `json:"open"`
	ByState map[string]int      `json:"by_state"`
	Items   []runConcernPayload `json:"items"`
	// OpenImplement is the AUTHORITATIVE count of open IMPLEMENT-stage
	// concerns, computed at the source over the FULL open set — before any
	// bounding/trimming/compaction the surfaces apply to Items (#3043). It
	// equals fishhawk_get_gate_view(stage_kind="implement").open, and the MCP
	// review-action hint reads THIS number rather than re-deriving a count
	// from the (possibly-partial) transported Items list. Only implement-stage
	// concerns can be routed into an implement fix-up, so a run whose only open
	// concerns are plan-stage ones reports OpenImplement:0 and the hint
	// correctly suppresses.
	OpenImplement int `json:"open_implement"`
	// SupersededImplement is the AUTHORITATIVE count of implement-stage
	// concerns a RETRY DISCARDED (state superseded) on this run (E45.83 /
	// #3618). A retry supersedes the prior attempt's open implement-review
	// concerns because they were raised against a tree that no longer exists;
	// that is correct, but it drops OpenImplement to 0, and the open set alone
	// is then indistinguishable from a review that genuinely settled. A
	// NON-ZERO value means those concerns were never ANSWERED by the tree the
	// gate is about to merge — only discarded.
	//
	// Only the COUNT is here. Each discarded concern's full row (id,
	// reviewer_model, severity, category, note, state_reason) is served by
	// GET /v0/runs/{run_id}/gate-view's settled[] ledger, which is where an
	// operator recovers the ids to route into a fix-up (a superseded
	// implement-stage concern of the target stage IS routable — see
	// resolveConcernsByID). It counts every superseded implement-stage row on
	// the run, NOT just the latest attempt's: the fail-safe direction, since a
	// discard from any attempt is one the merge candidate never answered.
	SupersededImplement int `json:"superseded_implement"`
}

// runConcernPayload is one open concern on the wire.
type runConcernPayload struct {
	ID        uuid.UUID `json:"id"`
	StageKind string    `json:"stage_kind"`
	Severity  string    `json:"severity"`
	Category  string    `json:"category"`
	openConcernState
	// HasSuggestedPatch reports whether the reviewer attached a mechanical
	// suggested_patch to this concern (#1165). Only the boolean is
	// surfaced — the diff text itself stays elided, keeping the payload
	// bounded; the fix-up apply path reads the patch server-side. (Unlike
	// the note, which this payload now surfaces as a bounded short_summary
	// label, the diff text is not reflected here at all.)
	HasSuggestedPatch bool `json:"has_suggested_patch"`
	// ShortSummary is a bounded, note-derived recognition label for this
	// concern (#2488): the reviewer note whitespace-collapsed to a single
	// line, at most concernShortSummaryMaxBytes bytes, with a trailing
	// concernShortSummaryMarker when the note is cut; equal to the whole
	// collapsed note when it already fits. OMITTED (omitempty) when the note
	// is empty or whitespace-only — i.e. non-blank AFTER whitespace
	// collapsing, so nothing is fabricated. A label keyed for READING; the
	// UUID above remains identity, so two concerns whose notes share a long
	// prefix MAY share a label — route fix-ups by id, never by this.
	ShortSummary string `json:"short_summary,omitempty"`
	// ClaimedByApproval reports that an approval's claims_concern_ids — named
	// explicitly, or expanded from the claims_all_open_plan_concerns shorthand —
	// covers THIS concern (E64.77 / #3318). Meaning: it will self-settle to the
	// terminal addressed_by_condition state at the first confirming implement
	// review and needs NO hand waive at the merge gate. That is only useful while
	// the concern is still OPEN — a settled one has left this list — so the marker
	// is what tells an operator, at the gate, which of the open concerns they can
	// leave alone. omitempty: an unclaimed concern marshals byte-identically to
	// pre-#3318.
	ClaimedByApproval bool `json:"claimed_by_approval,omitempty"`
	// ReviewerRole names which reviewer raised the concern (E55.10 / #3755): a
	// reviewer persona's name, "standard" for the stage's standard reviewer,
	// OMITTED for an unattributed legacy row (minted before migration 0092).
	// QuoteUnverified reports that the reviewer quoted a document passage the
	// server could not find in the text it injected, so the concern was
	// demoted to low at ingest. Both omitempty: a legacy row marshals
	// byte-identically.
	ReviewerRole    string `json:"reviewer_role,omitempty"`
	QuoteUnverified bool   `json:"quote_unverified,omitempty"`
}

// runDelegationPayload is the operator_agent delegation surface on the
// wire (ADR-040 / #1026): one entry per configured may_* knob, each
// carrying the named condition and whether current run state satisfies
// it, plus the effective block's must_page_human event list. Kept
// distinct from delegation.Result per the domain/wire separation the
// drive payloads follow.
type runDelegationPayload struct {
	Actions       []runDelegationActionPayload `json:"actions"`
	MustPageHuman []string                     `json:"must_page_human,omitempty"`
	// ReviewerRejectClass names the reviewer-reject page-event class the
	// run currently resolves to (#1378): gating_reviewer_reject (a reject
	// pages the human) or advisory_reviewer_reject (arbitrable /
	// auto-routed). Omitted when the implement stage is gateless — no
	// agent-reviewer authority — preserving byte-identical responses for
	// runs that resolve gateless.
	ReviewerRejectClass string `json:"reviewer_reject_class,omitempty"`
	// ModelPolicy is the effective operator_agent block's scenario-A
	// model-selection contract (#1421), passed through as static config.
	// Omitted when the block declares no model_policy, keeping
	// unconfigured responses byte-identical to today.
	ModelPolicy *runDelegationModelPolicyPayload `json:"model_policy,omitempty"`
	// Autonomy is the workflow-v2 autonomy TIER the effective block declared
	// (ADR-066 / #2222), omitted when the block declared only `actions`.
	//
	// Autonomy and Matrix are populated ONLY for a run whose cached workflow
	// spec routes to major >= 2. A campaign-level operator_agent override is
	// a delegation INPUT, not a grammar version, so a v0/v1 run driven by one
	// keeps surfacing through actions / must_page_human / reviewer_reject_class
	// exactly as today — its response stays byte-identical.
	Autonomy string `json:"autonomy,omitempty"`
	// Matrix is the resolved action matrix: every action class with its mode
	// and the provenance of that mode. It is the LEGIBILITY surface — an
	// operator reading `approve: gated (tier)` sees why an action is not
	// delegated — and is independent of actions, which still carries only
	// the classes the block actually delegates.
	Matrix []runDelegationMatrixPayload `json:"matrix,omitempty"`
}

// runDelegationActionPayload is one knob's evaluation on the wire.
// unmet_reason names the exact failed predicate when met is false.
//
// mode/source carry the workflow-v2 provenance of the class the knob came
// from and, like the payload's autonomy/matrix fields, are populated only
// for a routed major >= 2 — a v0/v1 knob block has no matrix, and its
// response stays byte-identical to today.
type runDelegationActionPayload struct {
	Action      string `json:"action"`
	Condition   string `json:"condition"`
	Met         bool   `json:"met"`
	UnmetReason string `json:"unmet_reason,omitempty"`
	Mode        string `json:"mode,omitempty"`
	Source      string `json:"source,omitempty"`
}

// runDelegationMatrixPayload is one resolved action CLASS on the wire
// (ADR-066 / #2222). The class vocabulary is the spec's (fixup, not the
// route_fixup verb the evaluated actions list uses) because this is the
// declared matrix reflected back, not an evaluation.
type runDelegationMatrixPayload struct {
	Action      string `json:"action"`
	Mode        string `json:"mode"`
	Condition   string `json:"condition,omitempty"`
	MinSeverity string `json:"min_severity,omitempty"`
	Source      string `json:"source"`
}

// runDelegationModelPolicyPayload mirrors spec.ModelPolicy on the wire
// (#1421): the scenario-A operator-agent model-selection contract,
// surfaced as static config for the operator agent to read and apply via
// #1416's per-stage override channels. Every field omitempty so an
// unconfigured (or partially configured) policy stays minimal.
type runDelegationModelPolicyPayload struct {
	Strategy string                             `json:"strategy,omitempty"`
	Defaults *runDelegationModelDefaultsPayload `json:"defaults,omitempty"`
	Allowed  []string                           `json:"allowed,omitempty"`
}

// runDelegationModelDefaultsPayload mirrors spec.ModelPolicyDefaults on
// the wire: the per-stage model the operator agent applies under the
// explicit_defaults strategy.
type runDelegationModelDefaultsPayload struct {
	Plan      string `json:"plan,omitempty"`
	Implement string `json:"implement,omitempty"`
	Review    string `json:"review,omitempty"`
}

// issueContextPayload mirrors run.IssueContext on the wire. Kept
// distinct from the domain type so a future field change in the
// store doesn't accidentally leak through the API surface.
type issueContextPayload struct {
	Title    string                `json:"title"`
	Body     string                `json:"body"`
	URL      string                `json:"url"`
	Number   int                   `json:"number"`
	Comments []issueCommentPayload `json:"comments,omitempty"`
	// Labels are the issue's label NAMES (E53.3 / #2226) — the producer
	// for the `applies_to` predicate's `labels` criterion. Because the
	// POST /v0/runs decoder uses DisallowUnknownFields, this tag must
	// stay exactly `labels` or a label-carrying create request 400s;
	// and because the same struct is the RESPONSE shape, dropping it
	// here would make the persisted snapshot unreadable to the operator
	// even though the gate evaluated it.
	Labels []string `json:"labels,omitempty"`
}

// issueCommentPayload mirrors run.IssueComment on the wire. Field
// names match the OpenAPI issue-comment schema (required [author,
// body, created_at]) that #618 published; because the POST /v0/runs
// decoder uses DisallowUnknownFields, these tags must stay exactly
// comments/author/body/created_at or a commented issue 400s.
type issueCommentPayload struct {
	Author    string `json:"author"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
}

func toRunResponse(r *run.Run) runResponse {
	resp := runResponse{
		ID:                      r.ID,
		Repo:                    r.Repo,
		WorkflowID:              r.WorkflowID,
		WorkflowSHA:             r.WorkflowSHA,
		TriggerSource:           string(r.TriggerSource),
		TriggerRef:              r.TriggerRef,
		State:                   string(r.State),
		ParentRunID:             r.ParentRunID,
		DecomposedFrom:          r.DecomposedFrom,
		SliceIndex:              r.SliceIndex,
		UpstreamRunID:           r.UpstreamRunID,
		PullRequestURL:          r.PullRequestURL,
		RetryAttempt:            r.RetryAttempt,
		MaxRetriesSnapshot:      r.MaxRetriesSnapshot,
		RunnerKind:              r.RunnerKind,
		Forge:                   runForge(r),
		RunnerKindResolved:      r.RunnerKindResolved,
		Drive:                   r.Drive,
		CostUSDTotal:            r.CostUSDTotal,
		ResolvedModel:           r.ResolvedModel,
		WorkingDir:              r.WorkingDir,
		PredictedRuntimeMinutes: r.PredictedRuntimeMinutes,
		RequiresCharter:         r.RequiresCharter,
		DocumentBaseCommit:      r.DocumentBaseCommit,
		AutoDispatch:            r.AutoDispatch,
		CreatedAt:               r.CreatedAt,
		UpdatedAt:               r.UpdatedAt,
	}
	if r.IssueContext != nil {
		resp.IssueContext = &issueContextPayload{
			Title:  r.IssueContext.Title,
			Body:   r.IssueContext.Body,
			URL:    r.IssueContext.URL,
			Number: r.IssueContext.Number,
			Labels: r.IssueContext.Labels,
		}
		if len(r.IssueContext.Comments) > 0 {
			comments := make([]issueCommentPayload, len(r.IssueContext.Comments))
			for i, c := range r.IssueContext.Comments {
				comments[i] = issueCommentPayload{
					Author:    c.Author,
					Body:      c.Body,
					CreatedAt: c.CreatedAt,
				}
			}
			resp.IssueContext.Comments = comments
		}
	}
	return resp
}

// createRunRequest mirrors POST /v0/runs's request body in
// v0.openapi.yaml. All four required fields must be present and
// non-empty; trigger_ref and runner_kind are optional.
type createRunRequest struct {
	Repo          string  `json:"repo"`
	WorkflowID    string  `json:"workflow_id"`
	WorkflowSHA   string  `json:"workflow_sha"`
	TriggerSource string  `json:"trigger_source"`
	TriggerRef    *string `json:"trigger_ref,omitempty"`
	// RunnerKind tags the execution backend per ADR-022 / #388.
	// Optional; defaults to github_actions when omitted (the v0
	// dominant case). The local-runner CLI (Phase C of E22 / #389)
	// passes `local`. Validated against `run.ValidRunnerKinds` at
	// the handler.
	RunnerKind string `json:"runner_kind,omitempty"`
	// Forge selects the run's forge (`github` | `gitlab`), E45.46 / #3463.
	// Optional; resolved through resolveCreateForge's ladder — explicit
	// value, else the registered accounts.provider for the repo owner, else
	// github. A gitlab run is stamped with the installation_ref registered
	// for the EXACT project path and skips the GitHub App lookup.
	Forge string `json:"forge,omitempty"`
	// WorkingDir binds the local checkout the run's local stages execute
	// in (E66.42 / #2482), recorded on the run row so every later
	// runner-spawning MCP verb inherits it instead of re-typing the path.
	// Optional; omitted leaves the run unbound (a github_actions run has no
	// local checkout to bind). Server-side validation is minimal and
	// transport-agnostic — the daemon cannot know a plain REST caller's
	// transport — so it rejects only a value that is non-empty and not
	// absolute (a relative binding would poison every inheriting verb). The
	// MCP layer owns the transport-conditional required/absolute admission.
	WorkingDir string `json:"working_dir,omitempty"`
	// WorkflowSpec is the YAML bytes of the workflow spec at the
	// requested workflow_sha, transported as a string. When
	// supplied (#411), the handler parses it, validates that
	// workflow_id is defined, persists the bytes on the run row
	// (matching the dispatcher's caching path), and creates one
	// Stage row per stage definition. When absent, the run row is
	// created with no stages — the legacy behaviour, retained so
	// API callers that just want to register a run record without
	// driving a lifecycle (e.g. integration test seeding) keep
	// working. The CLI's `fishhawk run start` flow always sends
	// the bytes via auto-discovery of `.fishhawk/workflows.yaml`
	// or the explicit --spec-file flag.
	WorkflowSpec string `json:"workflow_spec,omitempty"`
	// IssueContext is the cached payload from the operator's
	// `gh issue view` for issue-triggered runs minted outside the
	// webhook flow (#415). The CLI fetches the issue locally and
	// ships title/body/url/number inline so the prompt builder
	// has the full context — webhook-dispatched runs leave this
	// nil and fall through to the existing GitHub-fetch path
	// inside prompt.fillIssueContext. Only accepted with an
	// issue-anchored trigger_source (github_issue, on_demand,
	// scheduled, alert — see run.IsIssueAnchored); any other source is
	// refused 400 so the shape can't attach prose to non-issue runs.
	IssueContext *issueContextPayload `json:"issue_context,omitempty"`
	// Drive is the per-run drive-mode override (#1023 / #996 theme
	// 1). A pointer so absence is distinguishable from an explicit
	// false: nil inherits the workflow spec's `drive` default (false
	// when the spec doesn't set one or no spec is resolved); set, it
	// wins over the spec value. The resolved flag is snapshotted on
	// the run row at create time.
	Drive *bool `json:"drive,omitempty"`
	// AutoDispatch is the operator's opt-in to the ADR-104 Q3 host-dispatcher
	// mark (E88.2 / #4526): true stamps auto_dispatch on the minted run so
	// `fishhawk-mcp host-dispatch` may spawn its parked local stages. Omitted
	// or false leaves the run unmarked. The mark grants no gate act.
	AutoDispatch bool `json:"auto_dispatch,omitempty"`
	// BudgetOverride lets an operator force a run past a blocking
	// periodic budget that is over its limit for the current period
	// (#688 / ADR-030). When true and a blocking budget would
	// otherwise refuse the run with 402 budget_exhausted, the run is
	// admitted and a run_admitted_budget_override audit entry is
	// recorded. Ignored when no blocking budget is over — the field
	// only matters at the moment a budget would block.
	BudgetOverride bool `json:"budget_override,omitempty"`
	// AppliesToOverride lets an operator force a run past the requested
	// workflow's `applies_to` routing declaration (E53.3 / #2226) when
	// the change does not satisfy it. When true and the declaration
	// would otherwise refuse the run with 422 workflow_not_applicable,
	// the run is admitted and a RUN-SCOPED
	// run_admitted_applies_to_override audit entry is recorded — that
	// entry, not this field, is the override's source of truth, and the
	// plan gate looks it up to suppress its own deferred rejection.
	// Ignored when the declaration already accepts the change.
	AppliesToOverride bool `json:"applies_to_override,omitempty"`
	// AppliesToOverrideReason is REQUIRED whenever AppliesToOverride is
	// true: an empty or whitespace-only reason is a 400 and admits
	// nothing, so a bypass of a governance control is never unexplained.
	AppliesToOverrideReason string `json:"applies_to_override_reason,omitempty"`
	// UpstreamRunID, when set, names the upstream feature_change run whose
	// ci_green / review_merged a standalone deploy-only release run's
	// required_upstream pre-flight gate evaluates (E23.11 / #1417). Optional;
	// omitted (nil) leaves the deploy gate evaluating the CURRENT run (the
	// appended-deploy path). DISTINCT from parent_run_id (#216) — a deploy-
	// gate safety pointer, not a follow-up/lineage link. Persisted on the run
	// row and echoed on the response.
	UpstreamRunID *uuid.UUID `json:"upstream_run_id,omitempty"`
}

// validTriggerSources is the closed set per the workflow-spec and
// OpenAPI surface. New sources land in v0.x and require an explicit
// schema bump (see MVP_SPEC §7.1).
//
// DERIVED from run.ValidTriggerSources() rather than hand-written
// (E54.22 / #2826): the membership check AND the 400 message
// (validTriggerSourcesMessage) are both rendered from that one accessor, so
// adding a source there cannot leave this set — or the message an operator
// reads — behind.
var validTriggerSources = func() map[string]struct{} {
	m := make(map[string]struct{}, len(run.ValidTriggerSources()))
	for _, ts := range run.ValidTriggerSources() {
		m[string(ts)] = struct{}{}
	}
	return m
}()

// validTriggerSourcesMessage is the 400 body for an unrecognized
// trigger_source, rendered from the SAME accessor the membership check is
// built from so the message can never name a different set than the one
// enforced.
var validTriggerSourcesMessage = func() string {
	names := make([]string, 0, len(run.ValidTriggerSources()))
	for _, ts := range run.ValidTriggerSources() {
		names = append(names, string(ts))
	}
	return "trigger_source must be one of " + strings.Join(names, ", ")
}()

// validRunnerKindsMessage is the 400 body for an unrecognized runner_kind,
// rendered from run.ValidRunnerKinds (sorted, since the map has no order) so
// the message can never name a different set than the one enforced — the
// literal it replaces silently omitted gitlab_ci (E45.46 / #3463).
var validRunnerKindsMessage = func() string {
	names := make([]string, 0, len(run.ValidRunnerKinds))
	for k := range run.ValidRunnerKinds {
		names = append(names, k)
	}
	sort.Strings(names)
	return "runner_kind must be one of " + strings.Join(names, ", ")
}()

// GitLabInstallationResolver is the registry seam handleCreateRun and
// handleGetRun consult for a gitlab run (E45.46 / #3463). Satisfied by
// *account.GitLabProjectResolver; tests inject a fake. Both methods report
// (installation, found, err) with the account.Resolver posture: an ambiguous
// binding is found=false, a query error is propagated.
type GitLabInstallationResolver interface {
	ResolveGitLabProject(ctx context.Context, projectPath string) (account.GitLabInstallation, bool, error)
	ResolveGitLabInstallationByRef(ctx context.Context, ref string) (account.GitLabInstallation, bool, error)
}

// createForgeGitLabRunnerKinds is the runner_kind set a gitlab run admits:
// the operator-local runner (a GitLab project MAY be driven by a local
// runner — the decision #3463 records) and the gitlab_ci runner. github_actions
// cannot push to a GitLab project and empty would default to it, so both are
// refused BEFORE any registry lookup.
var createForgeGitLabRunnerKinds = []string{run.RunnerKindLocal, run.RunnerKindGitLabCI}

// resolveCreateForge is the POST /v0/runs forge ladder (E45.46 / #3463),
// evaluated after field validation and BEFORE the GitHub App installation
// lookup. In order: (1) an EXPLICIT req.Forge wins — `github` or `gitlab`;
// any other value is a 400 validation_failed naming both; (2) omitted →
// the registered accounts.provider for the repo owner via cfg.RepoProviders
// (found → that provider; a resolver ERROR → 503 forge_unresolvable, fail
// closed rather than guessing on a transient DB fault; not-found or an
// owner registered under BOTH forges → github); (3) no resolver wired →
// github.
//
// REST derives from the registry when `forge` is omitted; the MCP / CLI
// surfaces PIN `forge: github` explicitly whenever they fetched the issue
// from github.com via `gh` (a github.com-fetched issue is never attached to
// a gitlab run). The ladder itself is unchanged by that — explicit always
// wins — so the backend can never re-derive gitlab under such a request.
//
// Returns (forge, true) on success; on refusal it has written the error
// response and returns ("", false).
func (s *Server) resolveCreateForge(w http.ResponseWriter, r *http.Request, req *createRunRequest) (string, bool) {
	switch req.Forge {
	case identity.ProviderGitHub, webhook.ForgeGitLab:
		return req.Forge, true
	case "":
	default:
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"forge must be one of github, gitlab",
			map[string]any{"field": "forge", "got": req.Forge})
		return "", false
	}
	if s.cfg.RepoProviders == nil {
		return identity.ProviderGitHub, true
	}
	provider, found, err := s.cfg.RepoProviders.ResolveProvider(r.Context(), req.Repo)
	if err != nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "forge_unresolvable",
			"could not resolve the repo's forge from the installation registry; retry, or pass forge explicitly",
			map[string]any{"repo": req.Repo, "error": err.Error()})
		return "", false
	}
	if !found {
		return identity.ProviderGitHub, true
	}
	return provider, true
}

// resolveCreateGitLabInstallation is the gitlab branch of handleCreateRun
// (E45.46 / #3463), run only when the ladder resolved `gitlab`. In this
// order, each fail-closed: runner_kind must be local or gitlab_ci (400,
// observable before any registry lookup so an unregistered project still
// learns the pairing rule); the workflow_spec must be inline (422
// workflow_spec_required — there is no GitLab spec-fetch fallback); the
// registry must be wired (503 gitlab_unconfigured); the resolver must not
// fault (500); and the project must be registered under EXACTLY this path
// (422 gitlab_project_not_registered naming the register command). On
// success it returns the installation_ref to stamp on the run row; the
// GitHub App lookup is SKIPPED entirely for this branch.
//
// Returns (ref, true) on success; on refusal it has written the error
// response and returns (nil, false).
func (s *Server) resolveCreateGitLabInstallation(w http.ResponseWriter, r *http.Request, req *createRunRequest) (*string, bool) {
	if !slices.Contains(createForgeGitLabRunnerKinds, req.RunnerKind) {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"runner_kind must be one of "+strings.Join(createForgeGitLabRunnerKinds, ", ")+" for a gitlab run (github_actions cannot push to a GitLab project, and an omitted runner_kind defaults to it)",
			map[string]any{"field": "runner_kind", "got": req.RunnerKind, "forge": webhook.ForgeGitLab})
		return nil, false
	}
	if req.WorkflowSpec == "" {
		s.writeError(w, r, http.StatusUnprocessableEntity, "workflow_spec_required",
			"a gitlab run requires the inline workflow_spec; there is no GitLab spec-fetch fallback",
			map[string]any{"field": "workflow_spec", "forge": webhook.ForgeGitLab})
		return nil, false
	}
	if s.cfg.GitLabInstallations == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "gitlab_unconfigured",
			"this deployment has no installation registry (no database), so it cannot attribute a gitlab run to a registered project",
			map[string]any{"forge": webhook.ForgeGitLab})
		return nil, false
	}
	inst, found, err := s.cfg.GitLabInstallations.ResolveGitLabProject(r.Context(), req.Repo)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"could not resolve the gitlab installation for the project",
			map[string]any{"repo": req.Repo, "error": err.Error()})
		return nil, false
	}
	if !found {
		namespace, _, _ := strings.Cut(req.Repo, "/")
		s.writeError(w, r, http.StatusUnprocessableEntity, "gitlab_project_not_registered",
			"no gitlab installation is registered for project path "+req.Repo+" (exact match; an ambiguous double registration also lands here); register it with: "+
				"fishhawkd installation register --provider gitlab --account-key "+namespace+" --installation-ref gitlab:<project_id> --project-path "+req.Repo,
			map[string]any{"repo": req.Repo, "forge": webhook.ForgeGitLab})
		return nil, false
	}
	ref := inst.InstallationRef
	return &ref, true
}

// writeRunKeyConflict attributes the conflict in writeError's server-only
// cause field. Never echo the key or expose the other run to the caller.
func (s *Server) writeRunKeyConflict(w http.ResponseWriter, r *http.Request, occupantID uuid.UUID) {
	s.writeError(w, r, http.StatusConflict, "idempotency_key_conflict",
		"Idempotency-Key is already in use. Retry the original operation and target or choose a fresh key.",
		map[string]any{internalCauseKey: "occupant_run_id=" + occupantID.String()})
}

// handleCreateRun implements POST /v0/runs. Validates the request
// body, calls into the run repository, and returns the canonical
// Run JSON. The state machine starts every new run in
// run.StatePending.
func (s *Server) handleCreateRun(w http.ResponseWriter, r *http.Request) {
	if !s.requireWriteScope(w, r, "write:runs") {
		return
	}
	// A host-dispatcher/<host> subject (ADR-104 Q4, E88.2 / #4526) holds
	// write:runs to record its dispatch acts, but it is dispatch-only: it
	// never STARTS a run (and so can never stamp its own auto_dispatch mark).
	// bearerAuth's dispatcher route allowlist already refuses this route (and
	// recover, the other run-minting route) 403 host_dispatcher_route_forbidden;
	// this check is defense in depth for a caller that reaches the handler
	// directly. Refused before the body is read, so a refused request writes
	// nothing.
	if hostdispatcher.IsSubject(IdentityFrom(r.Context()).Subject) {
		s.writeError(w, r, http.StatusForbidden, "host_dispatcher_cannot_start_runs",
			"a host-dispatcher subject is dispatch-only and cannot start runs; start the run with an operator token or the campaign driver",
			nil)
		return
	}
	if s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "run_repo_unconfigured",
			"runs endpoint requires a configured run repository", nil)
		return
	}

	var req createRunRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body is not valid JSON or contains unknown fields",
			map[string]any{"error": err.Error()})
		return
	}

	// Reserved trigger sources. Two values are SYSTEM-ONLY, each minted by
	// exactly one in-process producer whose request carries an unexported
	// context-key marker:
	//
	//   - `scheduled` (E79.1 / #3725): the scheduler, via StartScheduledRun
	//     (scheduledAdmissionKey);
	//   - `alert` (E35.4 / #1601, ADR-053): the alert ingress's per-source
	//     auto_start, via StartAlertRun (alertAdmissionKey).
	//
	// Any other caller — however well-scoped its token — is refused here
	// with a DEDICATED code, FIRST in body validation and before any
	// repo-dependent gate, so a refused request touches no forge, spec or
	// audit state. The control is the marker, not the identity subject: an
	// HTTP request cannot set an unexported context key, while any subject
	// string is forgeable by whoever can mint a token. Each marker admits
	// ONLY its own source (a scheduler-marked request naming `alert` is
	// still refused). A marked request falls through and is exempted from
	// the ValidTriggerSources membership check below, which stays the
	// OPERATOR-SUBMITTABLE set.
	reservedAdmitted := false
	switch req.TriggerSource {
	case string(run.TriggerScheduled):
		if !isScheduledAdmission(r.Context()) {
			s.writeError(w, r, http.StatusBadRequest, "trigger_source_reserved",
				"trigger_source scheduled is reserved to the fishhawkd scheduler and cannot be submitted to POST /v0/runs; declare a workflow `schedule` and enable the scheduler (--enable-scheduler) instead",
				map[string]any{"field": "trigger_source", "got": req.TriggerSource})
			return
		}
		reservedAdmitted = true
	case string(run.TriggerAlert):
		if !isAlertAdmission(r.Context()) {
			s.writeError(w, r, http.StatusBadRequest, "trigger_source_reserved",
				"trigger_source alert is reserved to the fishhawkd alert ingress (POST /v0/triggers/alert) and cannot be submitted to POST /v0/runs; configure an alert source (FISHHAWKD_ALERT_SOURCES_FILE) with auto_start: true instead",
				map[string]any{"field": "trigger_source", "got": req.TriggerSource})
			return
		}
		reservedAdmitted = true
	}

	if req.Repo == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"repo is required", map[string]any{"field": "repo"})
		return
	}
	if req.WorkflowID == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"workflow_id is required", map[string]any{"field": "workflow_id"})
		return
	}
	if req.WorkflowSHA == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"workflow_sha is required", map[string]any{"field": "workflow_sha"})
		return
	}
	if _, ok := validTriggerSources[req.TriggerSource]; !ok && !reservedAdmitted {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			validTriggerSourcesMessage,
			map[string]any{"field": "trigger_source", "got": req.TriggerSource})
		return
	}
	if req.RunnerKind != "" {
		if _, ok := run.ValidRunnerKinds[req.RunnerKind]; !ok {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				validRunnerKindsMessage,
				map[string]any{"field": "runner_kind", "got": req.RunnerKind})
			return
		}
	}

	// working_dir, when supplied, must be absolute (E66.42 / #2482).
	// Persisting a relative binding would poison every later inheriting
	// verb, so reject it here — the one working_dir failure this
	// transport-agnostic layer can prevent on its own. The MCP layer adds
	// the transport-conditional required/absolute admission on top.
	if req.WorkingDir != "" && !filepath.IsAbs(req.WorkingDir) {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"working_dir must be an absolute path",
			map[string]any{"field": "working_dir", "got": req.WorkingDir})
		return
	}

	// IssueContext is only meaningful for ISSUE-ANCHORED runs (#415,
	// widened E54.22 / #2826). Reject the field on non-issue-anchored
	// triggers up front so the shape stays narrow — better a clear 400 now
	// than a prompt-time surprise when the cached payload turns out to
	// refer to nothing the prompt template will reference.
	//
	// on_demand is admitted alongside github_issue because it is anchored BY
	// DESIGN: ADR-065's groom stage declares
	// `inputs: [{source: github_issue, required: true}]`, so the run an
	// operator starts on-demand is exactly a run that must carry an issue
	// context. scheduled (E79.1 / #3725) is anchored when its schedule names
	// an `issue`, and reaches here only from the in-process scheduler; alert
	// (E35.4 / #1601) is always anchored on the incident issue the alert
	// ingress filed, and reaches here only from StartAlertRun. cli and ui
	// still 400 — they carry no issue at all.
	if req.IssueContext != nil && !(&run.Run{TriggerSource: run.TriggerSource(req.TriggerSource)}).IsIssueAnchored() {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"issue_context is only valid with an issue-anchored trigger_source (github_issue, on_demand, scheduled, alert)",
			map[string]any{"field": "issue_context", "trigger_source": req.TriggerSource})
		return
	}

	// The applies_to override's reason is REQUIRED (E53.3 / #2226).
	// Checked here, alongside the other field-shape validation and
	// BEFORE any spec resolution, so a reasonless override is a 400 that
	// admits nothing whether or not the workflow declares applies_to at
	// all — a governance bypass that reaches the audit log unexplained
	// is worse than one that never happens.
	if req.AppliesToOverride && strings.TrimSpace(req.AppliesToOverrideReason) == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"applies_to_override_reason is required when applies_to_override is true",
			map[string]any{"field": "applies_to_override_reason"})
		return
	}

	// Parse + validate the optional workflow_spec up front (#411).
	// Failing before idempotency / repository writes keeps a bad
	// spec from creating a half-formed run row. parsed is nil when
	// the caller didn't ship a spec — handled at the create-stages
	// step below.
	//
	// specBytes holds the raw YAML that gets cached on the run row.
	// Set by the inline-spec path or the GitHub-fetch fallback (#413).
	var (
		parsed         *spec.Spec
		workflowDef    spec.Workflow
		haveStageDefs  bool
		maxRetriesSnap int
		specBytes      []byte
	)

	// Resolve the repo's GitHub App installation best-effort (#713).
	// This runs for BOTH the inline-spec path (the one MCP/local runs
	// take — they ship the spec inline, so they'd otherwise skip the
	// GitHub-fetch branch below and never resolve an installation) and
	// the GitHub-fetch path. The resolved id is stamped onto the run row
	// so the runner's push_and_open_pr can mint an installation token and
	// the merge reconciler can poll the PR. When no installation is
	// attributable (non-App / local setup), the id stays nil and the
	// runner falls back to the operator's `gh` CLI token — so we do NOT
	// hard-fail here. The GitHub-fetch branch below DOES hard-fail on
	// ErrNotInstalled (it cannot read the spec without an installation);
	// it reuses installResolveErr instead of calling GetRepoInstallation
	// a second time.
	//
	// Forge ladder first (E45.46 / #3463): a gitlab run stamps the
	// registered installation_ref instead and SKIPS this GitHub App lookup
	// entirely — a GitLab project has no App installation to resolve, and
	// dialing api.github.com for it would be the cross-forge leak the
	// rest of the package refuses. The github branch below is byte-for-byte
	// the pre-#3463 behaviour.
	forgeID, ok := s.resolveCreateForge(w, r, &req)
	if !ok {
		return
	}
	var (
		installationID    *int64
		installationRef   *string
		installResolveErr error
	)
	if forgeID == webhook.ForgeGitLab {
		installationRef, ok = s.resolveCreateGitLabInstallation(w, r, &req)
		if !ok {
			return
		}
	}
	if s.cfg.GitHub != nil && forgeID != webhook.ForgeGitLab {
		if owner, name, ok := strings.Cut(req.Repo, "/"); ok && owner != "" && name != "" {
			id, err := s.cfg.GitHub.GetRepoInstallation(r.Context(), forge.RepoRef{Owner: owner, Name: name})
			switch {
			case err == nil:
				installationID = &id
			case errors.Is(err, forge.ErrNotInstalled):
				installResolveErr = err
			default:
				installResolveErr = err
				s.cfg.Logger.Warn("resolve repo installation failed; run created without an attributed installation",
					"repo", req.Repo, "error", err.Error())
			}
		}
	}

	if req.WorkflowSpec != "" {
		specBytes = []byte(req.WorkflowSpec)
		p, err := spec.ParseBytes(specBytes)
		if err != nil {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"workflow_spec failed to parse",
				map[string]any{"field": "workflow_spec", "error": err.Error()})
			return
		}
		wf, ok := p.Workflows[req.WorkflowID]
		if !ok {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"workflow_id not defined in workflow_spec",
				map[string]any{"field": "workflow_id", "got": req.WorkflowID})
			return
		}
		if len(wf.Stages) == 0 {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"workflow has no stages",
				map[string]any{"field": "workflow_id", "got": req.WorkflowID})
			return
		}
		parsed = p
		workflowDef = wf
		haveStageDefs = true
		maxRetriesSnap = webhook.WorkflowMaxRetries(wf)
	} else if s.cfg.GitHub != nil {
		// workflow_spec omitted but GitHub client is configured (#413).
		// Resolve the App's installation for the repo, then fetch the
		// spec at workflow_sha. Used by MCP-driven runs and cross-repo
		// CLI invocations that can't easily ship the spec inline.
		owner, name, ok := strings.Cut(req.Repo, "/")
		if !ok || owner == "" || name == "" {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"repo must be in owner/name format",
				map[string]any{"field": "repo", "got": req.Repo})
			return
		}
		// Reuse the installation resolved above. Unlike the inline path,
		// the fetch path genuinely needs the installation to read the
		// spec, so it hard-fails: ErrNotInstalled → 422, any other
		// resolve error → 500.
		if installResolveErr != nil {
			if errors.Is(installResolveErr, forge.ErrNotInstalled) {
				s.writeError(w, r, http.StatusUnprocessableEntity, "repo_not_installed",
					"GitHub App is not installed on the target repository",
					map[string]any{"repo": req.Repo})
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"could not resolve installation for repo",
				map[string]any{"error": installResolveErr.Error()})
			return
		}
		repoRef := forge.RepoRef{Owner: owner, Name: name}
		fc, err := s.cfg.GitHub.GetWorkflowSpec(r.Context(), forge.FromGitHubInstallationID(*installationID), repoRef, req.WorkflowSHA)
		if err != nil {
			if errors.Is(err, forge.ErrNotFound) {
				s.writeError(w, r, http.StatusUnprocessableEntity, "spec_not_found",
					"workflow spec not found at the given sha",
					map[string]any{"repo": req.Repo, "workflow_sha": req.WorkflowSHA})
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"could not fetch workflow spec from repo",
				map[string]any{"error": err.Error()})
			return
		}
		specBytes = fc.Content
		p, err := spec.ParseBytes(specBytes)
		if err != nil {
			s.writeError(w, r, http.StatusUnprocessableEntity, "spec_not_found",
				"fetched workflow spec failed to parse",
				map[string]any{"error": err.Error()})
			return
		}
		wf, ok := p.Workflows[req.WorkflowID]
		if !ok {
			s.writeError(w, r, http.StatusUnprocessableEntity, "spec_not_found",
				"workflow_id not defined in fetched workflow spec",
				map[string]any{"field": "workflow_id", "got": req.WorkflowID})
			return
		}
		if len(wf.Stages) == 0 {
			s.writeError(w, r, http.StatusUnprocessableEntity, "spec_not_found",
				"workflow in fetched spec has no stages",
				map[string]any{"field": "workflow_id", "got": req.WorkflowID})
			return
		}
		parsed = p
		workflowDef = wf
		haveStageDefs = true
		maxRetriesSnap = webhook.WorkflowMaxRetries(wf)
	}
	// Model-id validity layer (#1339). Validate every model named in the
	// resolved spec (executor.model + reviewers.agents[].model) against the
	// snapshot oracle BEFORE the idempotency / repository writes, so a
	// definitively-invalid model fails fast with a 422 and inserts no run row.
	// Fail-OPEN: a nil oracle, no snapshot (ok=false), or a stale one
	// (fresh=false) accepts with a warning — so the wired no-data oracle can
	// never hard-fail production today. Warnings are logged only this slice
	// (no HTTP response field; the user-facing surface lands with #1335).
	if parsed != nil {
		warnings, verr := spec.ValidateModels(parsed, s.cfg.ModelOracle)
		for _, wn := range warnings {
			s.cfg.Logger.Warn("workflow model unverifiable",
				"repo", req.Repo,
				"workflow_id", req.WorkflowID,
				"path", wn.Path,
				"code", wn.Code,
				"message", wn.Message)
		}
		if verr != nil {
			s.writeError(w, r, http.StatusUnprocessableEntity, "model_invalid",
				verr.Error(),
				map[string]any{"field": "workflow_spec", "workflow_id": req.WorkflowID})
			return
		}
	}

	// Idempotency-Key (ADR-164 D1). Among keyed runs, only recoveries
	// have a parent. Replay a prior start in this repo, regardless of
	// payload. An empty header skips the lookup.
	//
	// The lookup sits HERE, between validation and admission, and that
	// seam is load-bearing (#2366). Everything ABOVE it is REQUEST AND
	// SPEC VALIDATION: it emits no audit entry and makes no governance
	// or spend decision, so re-running it on a replay costs nothing and
	// keeps a replayed malformed body or unparseable spec on its
	// existing 400/422. Everything BELOW it — the plan-reviewer
	// capability gate, the blocking-budget gate, the applies_to gate —
	// is ADMISSION: each decides governance or spend AND appends to the
	// audit chain, so none may re-fire on a replay. Idempotency exists
	// to make a retried request a no-op, and a retry that appends to
	// the audit chain is not one: the applies_to override grant is a
	// PRECONDITION of admission (503 with no run row when the append
	// fails), so it is a load-bearing record rather than a log line,
	// and "how many times was this override granted?" must have one
	// answer per run, not one per delivery attempt. handleRecoverRun
	// (recover.go, "replay is not new spend") and handleCreateCampaign
	// (campaigns.go, replay resolved before the installation + epic
	// children query) already place their lookups on this seam.
	//
	// The honest residual: the spec fetch above the lookup can be a
	// GitHub round trip, which is external and mutable and may answer
	// differently on the retry. So a replayed create whose spec fetch
	// now fails gets that failure (422/500) rather than the run it
	// already created. Validation is not "deterministic on request
	// content"; it is merely free of audit and governance side effects,
	// which is the property this ordering actually needs.
	idempKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idempKey != "" {
		existing, err := s.cfg.RunRepo.GetRunByIdempotencyKey(r.Context(), req.Repo, idempKey)
		switch {
		case err == nil:
			if existing.ParentRunID != nil {
				s.writeRunKeyConflict(w, r, existing.ID)
				return
			}
			// Replay: return the prior run with 200 (not 201).
			// 200 is the idempotency convention — clients that
			// react to "201 Created" by, e.g., posting a Slack
			// notification get a chance to no-op on the replay.
			s.writeJSON(w, r, http.StatusOK, s.runResponseForViewer(r.Context(), existing))
			return
		case errors.Is(err, run.ErrNotFound):
			// First call with this key — fall through to create.
		default:
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"idempotency lookup failed", map[string]any{"error": err.Error()})
			return
		}
	}

	// Groom start guard (#5225). Refuses a new backlog-grooming run 409
	// grooming_run_parked while a non-terminal run of the same repo and
	// workflow is parked at its groom or confirm gate (grooming_start_guard.go).
	// The ordering is load-bearing:
	//
	//   - POST-REPLAY: the Idempotency-Key lookup above short-circuits first,
	//     so a replay (including the scheduler's window replay) still answers
	//     200 already_started rather than being refused by its own parked run.
	//   - PRE-ADMISSION: it runs BEFORE the plan-review capability gate,
	//     checkBlockingBudget and checkAppliesTo, so a refused groom appends no
	//     run_admitted_budget_override / run_admitted_applies_to_override grant
	//     and leaves no run row.
	//
	// KNOWN TRADE-OFF: a request this guard and a later gate would both refuse
	// gets grooming_run_parked, so no run_rejected_missing_charter (or
	// run_rejected_misconfigured) row is written for it. The charter control is
	// not weakened: the request is refused either way, and once the parked
	// groom clears it meets every later gate unchanged.
	if haveStageDefs && !s.checkNoParkedGroom(w, r, req.Repo, req.WorkflowID, workflowDef) {
		return
	}

	// Plan-review capability gate (#574 / ADR-027 / #955 / #1495). The spec is
	// authoritative for WHICH reviewers a gating plan stage (effective agent
	// count > 0, human == 0) runs; the FISHHAWKD_ENABLE_* / FISHHAWKD_ANTHROPIC_API_KEY
	// flags are deployment CAPABILITY gates, not policy switches. Two cases:
	//
	//   - COARSE no-backend gate (gatingReviewerProblem): NO reviewer backend
	//     is wired at all on this deployment. This is a deployment-wide
	//     misconfiguration — zero review infrastructure — so it still HARD-FAILS
	//     run creation with a run_rejected_misconfigured audit + 400,
	//     irrespective of any per-reviewer optional flag. Symmetric with the
	//     webhook dispatcher's coarse !PlanReviewerConfigured hard-fail so both
	//     run-create paths behave identically (#1495 binding condition, opt. b).
	//
	//   - PER-REVIEWER capability gap (unavailableSpecReviewers): a backend IS
	//     wired but a specific spec-declared reviewer's provider is unavailable.
	//     Run creation NO LONGER hard-fails — the spec is valid, only the
	//     deployment capability is missing. Emit a reviewer_capability_unavailable
	//     audit per unavailable reviewer honoring its optional flag (loud for
	//     optional:false, quiet for optional:true) and PROCEED; the reviewer
	//     degrades again at the runtime review loop with a *_review_skipped entry.
	//
	// Advisory mode (human > 0) is allowed through entirely: the human gate
	// remains authoritative and the runtime review loops record the degradation.
	//
	// Both branches append to the audit chain, so this gate sits BEHIND the
	// Idempotency-Key lookup above (#2366): it decides once per NEW run, not
	// once per delivery attempt of the same one.
	if haveStageDefs {
		for _, st := range workflowDef.Stages {
			if st.Type != spec.StageTypePlan || st.Reviewers == nil {
				continue
			}
			if planreview.ResolveAuthority(*st.Reviewers) != planreview.AuthorityGating {
				continue
			}
			if problem := s.gatingReviewerProblem(st.Reviewers); problem != "" {
				if s.cfg.AuditRepo != nil {
					payload, _ := json.Marshal(map[string]any{
						"reason":            "plan_reviewer_unconfigured",
						"stage":             st.ID,
						"workflow_id":       req.WorkflowID,
						"repo":              req.Repo,
						"configured_agents": st.Reviewers.AgentCount(),
					})
					systemKind := audit.ActorKind("system")
					if _, aerr := s.cfg.AuditRepo.AppendGlobalChained(r.Context(), audit.GlobalChainAppendParams{
						Timestamp: time.Now().UTC(),
						Category:  "run_rejected_misconfigured",
						ActorKind: &systemKind,
						Payload:   payload,
						AccountID: identityAccountID(r.Context()),
					}); aerr != nil {
						s.cfg.Logger.Warn("append run_rejected_misconfigured audit entry failed",
							"repo", req.Repo, "workflow_id", req.WorkflowID, "error", aerr.Error())
					}
				}
				s.writeError(w, r, http.StatusBadRequest, "plan_reviewer_unconfigured", problem, nil)
				return
			}
			// Capability-gate graceful degradation (#1495): a wired backend
			// missing this specific reviewer's provider does not reject the run.
			for _, u := range s.unavailableSpecReviewers(st.Reviewers) {
				s.emitReviewerCapabilityUnavailable(r.Context(), req.Repo, req.WorkflowID, st.ID, st.Reviewers.AgentCount(), u)
			}
		}
	}

	// Blocking periodic-budget admission gate (#688 / ADR-030). When
	// the resolved workflow declares an enforcement:blocking budget
	// whose current-period spend has reached limit_usd, refuse a NEW
	// run with 402 budget_exhausted unless the operator passed
	// budget_override. No-stage / no-spec requests have empty Budgets
	// and pass through. checkBlockingBudget writes the error response
	// (and the audit) on refusal.
	//
	// It is also POST-REPLAY (#2366): the Idempotency-Key lookup above
	// short-circuits a retry, so this gate decides once per NEW run
	// rather than once per request. A replay of an already-created run
	// is not new spend, so it is neither refused when the period has
	// since been exhausted nor re-credited with a second
	// run_admitted_budget_override grant.
	var budgetGrant *budgetOverrideGrant
	if haveStageDefs {
		admit, grant := s.checkBlockingBudget(w, r, req.Repo, req.WorkflowID, workflowDef.Budgets, req.BudgetOverride)
		if !admit {
			return
		}
		budgetGrant = grant
	}

	// applies_to routing admission gate (E53.3 / #2226 / ADR-066 fork 4).
	// Sits beside checkBlockingBudget and pre-insert for the same reason:
	// a refusal must leave no run row behind. It fires identically on
	// BOTH spec-resolution paths above (inline workflow_spec and the
	// GitHub fetch) because both converge on workflowDef/parsed before
	// reaching here. Fail-CLOSED, deliberately unlike the advisory
	// sweeps elsewhere in this package — see applies_to.go's header.
	//
	// Like checkBlockingBudget it is POST-REPLAY (#2366): it decides
	// once per NEW run, not once per request, so a replayed create
	// re-evaluates no routing predicate and appends no second
	// run_admitted_applies_to_override grant to the global chain.
	var appliesToOverride *appliesToOverrideRecord
	if haveStageDefs {
		var admit bool
		admit, appliesToOverride = s.checkAppliesTo(w, r, &req, parsed, workflowDef)
		if !admit {
			return
		}
	}

	// Charter admission gate (ADR-065 / E54.4 / #2236). A workflow that
	// produces a grooming report has nothing to rank the backlog against
	// unless the repo declares a charter, so it is refused here with 422
	// charter_required. Sits beside checkAppliesTo, immediately after it and
	// before CreateRunForTrigger, for the same two reasons: it is PRE-INSERT
	// (a refusal leaves no run row) and POST-REPLAY (a replayed
	// Idempotency-Key short-circuits above, so the gate decides once per NEW
	// run and appends no second audit entry). See charter_gate.go for where
	// this rule is — and is not — enforced.
	if haveStageDefs && !s.checkCharterDeclared(w, r, req.Repo, req.WorkflowID, workflowDef) {
		return
	}

	// Map the request's issue context (#415) to the domain value, then
	// hand the resolved inputs to CreateRunForTrigger — the single
	// integrating seam for run + stage creation, reused by the
	// campaign-driver ticker (E25.5 / #1444) so the create path lives in
	// one place rather than being duplicated per trigger source.
	var issueCtx *run.IssueContext
	if req.IssueContext != nil {
		issueCtx = &run.IssueContext{
			Title:  req.IssueContext.Title,
			Body:   req.IssueContext.Body,
			URL:    req.IssueContext.URL,
			Number: req.IssueContext.Number,
			Labels: req.IssueContext.Labels,
		}
		if len(req.IssueContext.Comments) > 0 {
			comments := make([]run.IssueComment, len(req.IssueContext.Comments))
			for i, c := range req.IssueContext.Comments {
				comments[i] = run.IssueComment{
					Author:    c.Author,
					Body:      c.Body,
					CreatedAt: c.CreatedAt,
				}
			}
			issueCtx.Comments = comments
		}
	}
	var idemp *string
	if idempKey != "" {
		k := idempKey
		idemp = &k
	}

	created, err := s.CreateRunForTrigger(r.Context(), CreateRunForTriggerParams{
		Repo:               req.Repo,
		WorkflowID:         req.WorkflowID,
		WorkflowSHA:        req.WorkflowSHA,
		TriggerSource:      run.TriggerSource(req.TriggerSource),
		TriggerRef:         req.TriggerRef,
		RunnerKind:         req.RunnerKind,
		WorkingDir:         req.WorkingDir,
		InstallationID:     installationID,
		InstallationRef:    installationRef,
		IssueContext:       issueCtx,
		Drive:              req.Drive,
		AutoDispatch:       req.AutoDispatch,
		IdempotencyKey:     idemp,
		UpstreamRunID:      req.UpstreamRunID,
		HaveStageDefs:      haveStageDefs,
		WorkflowDef:        workflowDef,
		WorkflowSpec:       specBytes,
		MaxRetriesSnapshot: maxRetriesSnap,
	})
	if err != nil {
		// CreateRunForTrigger wraps the stage-creation failure with the
		// "create stages failed" prefix and the run-row failure with
		// "create run failed"; surface that verbatim in details so the
		// existing diagnostic contract is preserved.
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"create run failed", map[string]any{"error": err.Error()})
		return
	}

	// Record the applies_to override RUN-SCOPED, now that a run id
	// exists. This entry — not the request field — is the override's
	// source of truth: the plan gate looks it up to suppress its own
	// deferred rejection, and it is the only record a RUN-SCOPED audit
	// read ever returns. An append failure therefore ABANDONS the run
	// (cancel + 503) rather than being warn-logged: for an
	// admission-only (labels/trigger) violation there is no second
	// evaluation point, so proceeding would run the change to completion
	// on a bypass the run's own audit chain does not carry.
	if oerr := s.recordAppliesToOverride(r.Context(), created.ID, appliesToOverride); oerr != nil {
		s.abandonUnauditedOverrideRun(w, r, created.ID, appliesToOverride, oerr)
		return
	}

	// Bind an override-admitted grant to the created run (ADR-030 Amendment
	// A1): the run_budget_override_bound row is what exempts this run, and its
	// DecomposedFrom descendants, from the host dispatcher's budget check.
	// POST-REPLAY like the gate above, so a replayed Idempotency-Key binds
	// nothing twice. A failed append is surfaced (recorded:false + remedy),
	// never fatal: the run stays admitted and unbound, which is fail-safe.
	resp := s.runResponseForViewer(r.Context(), created)
	binding := s.bindBudgetOverride(r.Context(), created.ID, budgetGrant, "create")
	resp.BudgetOverrideBinding = binding
	s.writeJSON(w, r, http.StatusCreated, resp)
}

// StartRunForCampaignIssue resolves the workflow context for a campaign's
// issue and starts a run for it through CreateRunForTrigger (E25.5 / #1444).
// A campaign carries only its repo + the issue refs — no workflow context —
// so this resolves the GitHub App installation, fetches + parses the workflow
// spec at workflowRef (empty = the repo's default branch), and uses the
// fetched blob SHA as the run's workflow_sha. The run is created with
// trigger_source=github_issue and trigger_ref=issueRef so the runner's
// prompt builder fetches the issue context.
//
// It also best-effort hydrates the run row's IssueContext (title/body/url/
// number + comments) from GitHub at mint time (#1721). This matters for a
// decomposed parent: its fan-out children inherit the parent's IssueContext to
// build their headers and degraded prompt context, and a nil parent context
// previously left every child headerless. Correctness of child scope narrowing
// now rests on the persisted SliceIndex linkage (see matchDecomposedSubPlan),
// not on this context; hydration is purely additive. A parse or fetch failure
// logs a warn and proceeds with IssueContext=nil so hydration NEVER blocks a
// run start.
//
// Requires a configured GitHub client (the campaign repo carries no inline
// spec). Returns an error rather than starting a run when the installation or
// spec can't be resolved — the driver leaves the item un-started and retries
// next tick.
//
// runnerKind selects the execution backend (ADR-022): empty applies the
// repo-layer default (github_actions) — the GHA auto-driver path — while the
// operator-driven campaign start (E26.2 / #1481) passes "local" so the
// campaign's runs execute through the local dogfood loop. runner_kind affects
// only execution dispatch, not spec resolution, so the GitHub fetch below is
// unaffected by the choice.
//
// The inputs travel in a params struct (StartRunForCampaignIssueParams): six
// adjacent same-typed string parameters are a transposition hazard the compiler
// cannot catch, and the campaign path now carries a WorkingDir binding
// (E48.69 / #2498) that the positional signature would only widen.
func (s *Server) StartRunForCampaignIssue(ctx context.Context, p StartRunForCampaignIssueParams) (*run.Run, error) {
	if s.cfg.GitHub == nil {
		return nil, errors.New("campaign run start requires a configured GitHub client")
	}
	owner, name, ok := strings.Cut(p.Repo, "/")
	if !ok || owner == "" || name == "" {
		return nil, fmt.Errorf("campaign repo %q is not in owner/name form", p.Repo)
	}
	repoRef := forge.RepoRef{Owner: owner, Name: name}

	instID, err := s.cfg.GitHub.GetRepoInstallation(ctx, repoRef)
	if err != nil {
		return nil, fmt.Errorf("resolve installation for %s: %w", p.Repo, err)
	}

	fc, err := s.cfg.GitHub.GetWorkflowSpec(ctx, forge.FromGitHubInstallationID(instID), repoRef, p.WorkflowRef)
	if err != nil {
		return nil, fmt.Errorf("fetch workflow spec for %s: %w", p.Repo, err)
	}
	parsed, err := spec.ParseBytes(fc.Content)
	if err != nil {
		return nil, fmt.Errorf("parse workflow spec for %s: %w", p.Repo, err)
	}
	wf, ok := parsed.Workflows[p.WorkflowID]
	if !ok {
		return nil, fmt.Errorf("workflow %q not defined in %s spec", p.WorkflowID, p.Repo)
	}
	if len(wf.Stages) == 0 {
		return nil, fmt.Errorf("workflow %q in %s spec has no stages", p.WorkflowID, p.Repo)
	}

	// Charter admission gate (ADR-065 / E54.4 / #2236), the campaign seam.
	// This path resolves an OPERATOR-NAMED workflow_id out of the repo's own
	// fetched spec, so — unlike handleCreateRun's haveStageDefs=false branch —
	// it is not structurally barred from carrying a grooming-capable workflow.
	// It therefore gets the same gate as the HTTP seam, sharing the same
	// decision core, and fires PRE-MINT so a refusal leaves no run row (AC8).
	// The ctx/error arm rather than the HTTP one: this function holds no
	// ResponseWriter, and its callers already map a start failure to their own
	// response (the item-run endpoint) or leave the item un-started for the
	// next tick (the driver).
	if err := s.ensureCharterDeclared(ctx, p.Repo, p.WorkflowID, wf); err != nil {
		return nil, err
	}

	triggerRef := p.IssueRef
	// Best-effort IssueContext hydration (#1721): parse the issue number and
	// fetch title/body/url/number + comments so campaign-minted parents carry
	// the same cached context as CLI/webhook runs. A decomposed parent's
	// children inherit this to build their headers + degraded prompt context.
	// Degrades to nil on a parse or fetch failure — hydration never blocks the
	// start; child scope correctness rests on the SliceIndex linkage instead.
	issueCtx := s.hydrateCampaignIssueContext(ctx, instID, repoRef, p.IssueRef)
	return s.CreateRunForTrigger(ctx, CreateRunForTriggerParams{
		Repo:               p.Repo,
		WorkflowID:         p.WorkflowID,
		WorkflowSHA:        fc.SHA,
		TriggerSource:      run.TriggerGitHubIssue,
		TriggerRef:         &triggerRef,
		RunnerKind:         p.RunnerKind,
		WorkingDir:         p.WorkingDir,
		AutoDispatch:       p.AutoDispatch,
		InstallationID:     &instID,
		IssueContext:       issueCtx,
		HaveStageDefs:      true,
		WorkflowDef:        wf,
		WorkflowSpec:       fc.Content,
		MaxRetriesSnapshot: webhook.WorkflowMaxRetries(wf),
	})
}

// StartRunForCampaignIssueParams carries the inputs StartRunForCampaignIssue
// resolves a campaign issue's run from (E48.69 / #2498). A params struct rather
// than positional args: the method previously took six adjacent same-typed
// strings, a transposition hazard the compiler cannot catch, and the repo
// already uses this idiom for CreateRunForTriggerParams next door.
type StartRunForCampaignIssueParams struct {
	// Repo is the campaign repo as owner/name.
	Repo string
	// IssueRef is the campaign item's issue ref to start.
	IssueRef string
	// WorkflowID is the workflow to run for the issue.
	WorkflowID string
	// WorkflowRef is the git ref to fetch the spec at; empty = the repo's
	// default branch.
	WorkflowRef string
	// RunnerKind selects the execution backend; empty = the repo-layer
	// github_actions default.
	RunnerKind string
	// WorkingDir binds the minted run's local checkout (E48.69 / #2498) so
	// every later runner-spawning verb inherits it. Empty means an UNBOUND run
	// — the github_actions / auto-driver case, which spawns no local runner and
	// so binds no checkout.
	WorkingDir string
	// AutoDispatch stamps the ADR-104 Q3 host-dispatcher mark on the minted
	// run (E88.2 / #4526). The campaign driver's starter stamps it true; the
	// operator item start passes its request's explicit auto_dispatch opt-in
	// (#5266, ADR-104 Q3 "by operator flag"), so an operator-started item run
	// is marked only when the operator asked for it. Nothing infers the mark
	// from the deployment's driver posture.
	AutoDispatch bool
}

// RunStartIncompleteError is CreateRunForTrigger's post-mint failure: the run
// row RunID was persisted by RunRepo.CreateRun, but creating its stages failed
// (#5266). A campaign item starter matches it with errors.As to cancel the run
// it can no longer link, instead of leaving an unlinked, possibly
// host-dispatch-marked run behind. Error() keeps the pre-#5266 text
// "create stages failed: <cause>" and Unwrap returns the cause, so every other
// caller sees the same diagnostic and the same wrapped error.
type RunStartIncompleteError struct {
	RunID uuid.UUID
	Err   error
}

func (e *RunStartIncompleteError) Error() string {
	return fmt.Sprintf("create stages failed: %v", e.Err)
}

// Unwrap returns the stage-creation cause.
func (e *RunStartIncompleteError) Unwrap() error { return e.Err }

// hydrateCampaignIssueContext best-effort fetches a campaign item's issue into
// a *run.IssueContext for caching on the run row (#1721). Returns nil (and
// warn-logs) when the ref can't be parsed as issue:N or the GitHub fetch
// fails, so hydration never blocks a campaign run start. A comment-list fetch
// failure degrades to title+body (the comments slice stays nil) rather than
// discarding the whole context.
func (s *Server) hydrateCampaignIssueContext(ctx context.Context, instID int64, repoRef forge.RepoRef, issueRef string) *run.IssueContext {
	number, ok := parseIssueRef(issueRef)
	if !ok {
		s.cfg.Logger.Warn("campaign run start: issue ref not parseable; proceeding without issue context",
			"repo", repoRef.Owner+"/"+repoRef.Name, "issue_ref", issueRef)
		return nil
	}
	issue, err := s.cfg.GitHub.GetIssue(ctx, forge.FromGitHubInstallationID(instID), repoRef, number)
	if err != nil {
		s.cfg.Logger.Warn("campaign run start: hydrate issue context failed; proceeding without",
			"repo", repoRef.Owner+"/"+repoRef.Name, "issue", number, "error", err.Error())
		return nil
	}
	ic := &run.IssueContext{
		Title:  issue.Title,
		Body:   issue.Body,
		URL:    fmt.Sprintf("https://github.com/%s/%s/issues/%d", repoRef.Owner, repoRef.Name, number),
		Number: number,
	}
	comments, err := s.cfg.GitHub.ListIssueComments(ctx, forge.FromGitHubInstallationID(instID), repoRef, number)
	if err != nil {
		s.cfg.Logger.Warn("campaign run start: list issue comments failed; proceeding with title+body",
			"repo", repoRef.Owner+"/"+repoRef.Name, "issue", number, "error", err.Error())
		return ic
	}
	for _, c := range comments {
		ic.Comments = append(ic.Comments, run.IssueComment{
			Author:    c.Author,
			Body:      c.Body,
			CreatedAt: c.CreatedAt,
		})
	}
	return ic
}

// CreateRunForTriggerParams carries the already-resolved inputs
// CreateRunForTrigger needs to mint a run + its stages. The caller is
// responsible for all validation, installation resolution, and workflow-spec
// parsing — handleCreateRun does this from the HTTP request; the
// campaign-driver adapter (E25.5 / #1444) does it from the campaign's repo +
// issue ref. Splitting validation (caller) from creation (this struct) keeps
// the create path in one place without coupling the driver to HTTP decoding.
type CreateRunForTriggerParams struct {
	Repo          string
	WorkflowID    string
	WorkflowSHA   string
	TriggerSource run.TriggerSource
	TriggerRef    *string
	// RunnerKind is empty for "use the repo-layer default"
	// (RunnerKindGitHubActions); callers pass a validated non-default
	// explicitly (the API handler validates; the campaign adapter passes
	// the operator-selected kind).
	RunnerKind string
	// WorkingDir binds the run's local checkout (E66.42 / #2482), recorded
	// on the run row so every later runner-spawning MCP verb inherits it.
	// Empty for an unbound run (a github_actions run, or the campaign
	// adapter, which spawns no local runner). The API handler validates it
	// is absolute when non-empty before passing it here.
	WorkingDir string
	// InstallationID is the best-effort resolved GitHub App installation
	// (#713); nil when no App is attributable.
	InstallationID *int64
	// InstallationRef is the ADR-057 / ADR-058 forge-neutral credential
	// handle stamped on a gitlab run (`gitlab:<project_id>`, E45.46 /
	// #3463), resolved from the registered installation whose project_path
	// exactly equals Repo. Nil for every github run minted here — the
	// GitHub ref is derived from InstallationID by the persistence layer.
	InstallationRef *string
	// IssueContext caches the triggering issue's title/body/url/number on
	// the run row (#415); nil for non-issue triggers.
	IssueContext *run.IssueContext
	// Drive is the per-run advancement override (#1023). Nil → use the
	// workflow spec's drive default; non-nil wins.
	Drive *bool
	// AutoDispatch is the starter-stamped ADR-104 Q3 host-dispatcher mark
	// (E88.2 / #4526), persisted verbatim on the run row. The campaign
	// driver passes true, an operator POST /v0/runs passes its opt-in, and
	// the webhook path never reaches this seam marked.
	AutoDispatch bool
	// IdempotencyKey makes the create idempotent against (Repo, key) when
	// non-nil.
	IdempotencyKey *string
	// UpstreamRunID names the upstream feature_change run whose ci_green /
	// review_merged a standalone deploy-only release run's required_upstream
	// pre-flight gate evaluates (E23.11 / #1417). Nil → the gate evaluates
	// the current run (the appended-deploy path). NOT parent_run_id (#216).
	UpstreamRunID *uuid.UUID

	// HaveStageDefs reports whether WorkflowDef carries resolved stage
	// definitions. When true the run row caches WorkflowSpec +
	// MaxRetriesSnapshot and one Stage row is created per WorkflowDef.Stages.
	HaveStageDefs bool
	// WorkflowDef is the resolved workflow definition; consulted only when
	// HaveStageDefs.
	WorkflowDef spec.Workflow
	// WorkflowSpec is the validated raw spec bytes cached on the run row so
	// the trace handler's policy re-evaluation reads from storage.
	WorkflowSpec []byte
	// MaxRetriesSnapshot is the workflow's on_ci_failure.max_retries cap at
	// create time (#280).
	MaxRetriesSnapshot int
}

// CreateRunForTrigger mints a run and its stages from already-resolved
// inputs, then runs the post-create hooks (deploy-first park, board
// transition). It is the single integrating seam for run creation: the HTTP
// handler (handleCreateRun) and the campaign-driver ticker both route through
// it so stage seeding, the deploy-first Advance, and the run_started board
// edge are never duplicated. Returns the created run; on failure the error is
// prefixed "create run failed" or "create stages failed" so callers can
// surface the existing diagnostic. The stage-creation failure — its only error
// return AFTER RunRepo.CreateRun persisted the row — is a
// *RunStartIncompleteError naming that run (#5266).
func (s *Server) CreateRunForTrigger(ctx context.Context, p CreateRunForTriggerParams) (*run.Run, error) {
	// Build the forge credential scope from the best-effort App installation
	// (#713) for the required-checks capture below. A nil installation → a
	// zero scope, which captureRequiredChecks reads as "no credential → nil
	// snapshot" (the #2506 degrade). Kept forge-neutral here per the #1855
	// credential-scope contract; the *int64 lives only on the sanctioned run
	// persistence field.
	var checksScope forge.CredentialScope
	if p.InstallationID != nil {
		checksScope = forge.FromGitHubInstallationID(*p.InstallationID)
	}
	createParams := run.CreateRunParams{
		Repo:          p.Repo,
		WorkflowID:    p.WorkflowID,
		WorkflowSHA:   p.WorkflowSHA,
		TriggerSource: p.TriggerSource,
		TriggerRef:    p.TriggerRef,
		// Empty RunnerKind → repo layer applies the default
		// (RunnerKindGitHubActions).
		RunnerKind: p.RunnerKind,
		// WorkingDir binds the run's local checkout (E66.42 / #2482); empty
		// for an unbound run. Persisted verbatim onto the run row.
		WorkingDir: p.WorkingDir,
		// Best-effort App installation (#713). Nil when no App is
		// installed; the runner then falls back to the operator's `gh` token.
		InstallationID: p.InstallationID,
		// Registered gitlab installation (E45.46 / #3463); nil on github.
		InstallationRef: p.InstallationRef,
		IssueContext:    p.IssueContext,
		IdempotencyKey:  p.IdempotencyKey,
		UpstreamRunID:   p.UpstreamRunID,
		// The starter-stamped host-dispatcher mark (ADR-104 Q3, #4526).
		AutoDispatch: p.AutoDispatch,
		// Capture the required-status-checks snapshot for the local / MCP /
		// CLI / campaign create paths (#2506), from the best-effort App
		// installation resolved at handleCreateRun (runs.go, #713). Fail-safe:
		// captureRequiredChecks returns NIL (never a present-but-empty
		// snapshot) on every degrade, so a run whose checks can't be
		// authoritatively resolved parks at #2497's checks_unresolved rather
		// than regressing to vacuous green. NOTE the campaign-ticker exposure:
		// this same seam is the campaign driver's per-item chokepoint, so the
		// lookup is bounded by requiredChecksCaptureTimeout (see the capture
		// helper). Nil when no App is attributable (local `gh`-token runs) —
		// the pre-#2506 posture, honestly unresolved rather than falsely green.
		RequiredChecksSnapshot: s.captureRequiredChecks(ctx, p.Repo, checksScope),
	}
	// Persist the grooming determination (E54.13 / #2806): the SAME pure
	// structural predicate the charter admission gate just evaluated, recorded
	// while the spec is known-parseable, so the prompt-serve path reads a fact
	// instead of re-deriving it from a cached spec that may since have been
	// corrupted. Stamped UNCONDITIONALLY — outside the HaveStageDefs block —
	// so a row minted here NEVER carries NULL: HaveStageDefs == false means no
	// workflow definition was resolved at all, WorkflowDef is the zero
	// spec.Workflow, and the predicate is false by construction (the argument
	// charter_gate.go records), so FALSE is the honest value there. NULL is
	// left to mean "no persisted determination" — a row minted before
	// migration 0082, or a child inheriting nil from such a parent.
	requiresCharter := WorkflowRequiresCharter(p.WorkflowDef)
	createParams.RequiresCharter = &requiresCharter
	// Record the run-admission document base commit (E55.7 / #3746): the
	// default-branch head pinned to a 40-hex commit through the document seam,
	// which every run-admission document declaration for this run (and every
	// child inheriting it through run.ChildParamsFrom) is resolved at. Stamped
	// UNCONDITIONALLY, like RequiresCharter above. Best-effort and bounded by
	// documentBaseCaptureTimeout: every capture failure records NIL — never an
	// error, never a blocked create — and nil withholds those documents with a
	// named degradation at prompt serve instead of reading a mutable ref.
	createParams.DocumentBaseCommit = s.captureDocumentBaseCommit(ctx, p.Repo)
	if p.HaveStageDefs {
		// Cache the validated spec bytes on the row so the trace handler's
		// policy re-evaluation reads constraints from storage instead of
		// refetching (mirrors dispatcher.createRun).
		createParams.WorkflowSpec = p.WorkflowSpec
		createParams.MaxRetriesSnapshot = p.MaxRetriesSnapshot
		// Drive default from the workflow spec (#1023); the per-run override
		// below wins when present.
		createParams.Drive = p.WorkflowDef.Drive
	}
	if p.Drive != nil {
		createParams.Drive = *p.Drive
	}

	created, err := s.cfg.RunRepo.CreateRun(ctx, createParams)
	if err != nil {
		return nil, fmt.Errorf("create run failed: %w", err)
	}

	// Create one Stage row per stage definition in the spec. The
	// required-checks snapshot is captured above via captureRequiredChecks
	// (#2506) — the premise the old "deliberately skipped, no token" note
	// rested on is obsolete: handleCreateRun resolves the App installation
	// best-effort for the inline-spec path too (#713), so a token IS
	// available whenever an App is attributable, and its absence degrades to
	// a nil snapshot rather than a skip.
	var createdStages []*run.Stage
	if p.HaveStageDefs {
		createdStages, err = webhook.CreateStagesFromSpec(ctx, s.cfg.RunRepo, created.ID, p.WorkflowDef.Stages)
		if err != nil {
			// The run row already committed: return the typed post-mint
			// failure so a campaign starter can cancel the run it cannot
			// link (#5266). Its Error() keeps the "create stages failed"
			// text, so every other caller sees the same diagnostic.
			return nil, &RunStartIncompleteError{RunID: created.ID, Err: err}
		}
	}

	// Deploy-first creation park (E23.13 / #1429). A standalone delegating
	// release run's only stage is a deploy stage, which has no agent or runner —
	// so unlike a plan/implement-first run there is NO operator-driven
	// fishhawk_run_stage entry to trigger orchestrator.Advance, and the deploy
	// stage would otherwise sit at pending forever. When the FIRST stage is a
	// deploy stage, kick Advance at creation: it transitions the run
	// pending → running and parks the deploy stage pending → awaiting_deploy_approval
	// (orchestrator.go's deploy guard), making the pre-execution approval gate
	// reachable. Gated STRICTLY on the first stage being a deploy stage so
	// agent-first runs keep their operator-driven entry. Best-effort: an Advance
	// error WARN-logs and never unwinds the created run.
	if len(createdStages) > 0 && createdStages[0].Type == run.StageTypeDeploy && s.cfg.Orchestrator != nil {
		if _, aerr := s.cfg.Orchestrator.Advance(ctx, created.ID); aerr != nil {
			s.cfg.Logger.Warn("deploy-first creation Advance failed; deploy stage left pending (re-poll will re-reach the gate)",
				"run_id", created.ID.String(), "error", aerr.Error())
		} else {
			s.recordDriveDeployInitialization(ctx, created, createdStages[0])
		}
	}

	if len(createdStages) > 0 && humanReviewFirstUninitialized(createdStages[0]) {
		if err := s.initializeHumanReviewFirst(ctx, created, createdStages); err != nil {
			s.cfg.Logger.Warn("review-first creation initialization failed", "run_id", created.ID.String(), "error", err.Error())
		}
		// Return the initialized state, not the pre-Advance creation snapshot.
		if initialized, err := s.cfg.RunRepo.GetRun(ctx, created.ID); err == nil {
			created = initialized
		}
	}

	// Emit the run_started board transition for the just-created run
	// (#1123) — the local-runner / API / campaign-driver run-creation emit
	// point that parallels the webhook dispatcher's run_started emit. Without
	// it a non-webhook run's card never leaves Backlog, and every later board
	// edge then SKIPS on the never-fight-the-human expected-source gate.
	// Best-effort: the hook no-ops for a non-issue TriggerRef and for
	// unconfigured conventions, and board failures only WARN-log.
	s.boardTransitionForRun(ctx, created, lifecycleRunStarted)

	// Record the run's declared per-stage permissions/egress ONCE at creation
	// (E53.5 / #2228) — the deterministic once-per-run point that both the HTTP
	// handler and the campaign driver route through. Best-effort and
	// declaration-only; no-op when the workflow declares no such block.
	if p.HaveStageDefs {
		s.emitStagePermissionsDeclared(ctx, created.ID, p.WorkflowDef)
	}

	return created, nil
}

// recordDriveDeployInitialization stamps the drive engine's
// deploy_initialization rule (E23.13 / #1429) after a deploy-first run's
// creation-time orchestrator.Advance parks the deploy stage at its
// pre-execution approval gate. No-ops for non-drive runs, when no engine is
// wired, or when no run repo is wired (best-effort: the park already landed; a
// missing stamp degrades attribution, never the run). Modeled on
// recordDrivePlanApproved / recordDriveFixupRepark. The entry is keyed to the
// parked deploy stage and carries the operator's approve-the-deploy-intent next
// action — the run is now parked awaiting that judgment.
func (s *Server) recordDriveDeployInitialization(ctx context.Context, runRow *run.Run, deployStage *run.Stage) {
	if s.drive == nil || s.cfg.RunRepo == nil || !runRow.Drive {
		return
	}
	out := drive.EvaluateDeployInitialization()
	s.drive.Record(ctx, runRow.ID, &deployStage.ID, drive.Advance{
		Rule:       drive.RuleDeployInitialization,
		From:       "deploy:pending",
		To:         "deploy:awaiting_deploy_approval",
		Event:      "deploy-first run created; orchestrator parked the deploy stage at its pre-execution approval gate",
		Parked:     true,
		NextAction: out.NextAction,
	})
}

// handleGetRun implements GET /v0/runs/{run_id}. Returns 404 with
// the run_not_found code if the ID doesn't resolve, and 400 if the
// path parameter isn't a valid UUID.
// resolveRunForgeBaseURL resolves a gitlab run's instance root for the
// single-run read (E45.46 / #3463): the registered installation's
// forge_base_url when the run carries an installation_ref that resolves and
// the column is non-empty, else cfg.GitLabBaseURL, else "" (omitted). A
// registry error is warn-logged and falls to the deployment default; it is a
// read surface, not a gate, and the spawn-side consumer fails closed on an
// empty value.
func (s *Server) resolveRunForgeBaseURL(ctx context.Context, got *run.Run) string {
	if s.cfg.GitLabInstallations != nil && got.InstallationRef != nil && *got.InstallationRef != "" {
		inst, found, err := s.cfg.GitLabInstallations.ResolveGitLabInstallationByRef(ctx, *got.InstallationRef)
		switch {
		case err != nil:
			s.cfg.Logger.Warn("resolve gitlab installation for forge_base_url failed; falling back to the deployment default",
				"run_id", got.ID.String(), "installation_ref", *got.InstallationRef, "error", err.Error())
		case found && inst.ForgeBaseURL != "":
			return inst.ForgeBaseURL
		}
	}
	return s.cfg.GitLabBaseURL
}

// runDispatchHoldReadWrites reports whether GET /v0/runs/{id} may drive the
// until_merged backstop's writes (#4762): an authenticated caller that is not
// a run-bound agent token (whose read would otherwise write onto an
// ancestor's chain) and whose account owns runRow, or runRow is untenanted
// (enforceAccount's ownership predicate). Anyone else reads the pure
// projection.
func runDispatchHoldReadWrites(id Identity, runRow *run.Run) bool {
	if id.IsAnonymous() || isRunBoundSubject(id.Subject) {
		return false
	}
	return runRow.AccountID == "" || runRow.AccountID == id.AccountID
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	if s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "run_repo_unconfigured",
			"runs endpoint requires a configured run repository", nil)
		return
	}

	runID, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": r.PathValue("run_id")})
		return
	}
	// include=campaign_link (E88.2 / #4526) and include=dispatch_budget
	// (#5473) are validated BEFORE any read, so a malformed or refused include
	// touches no store.
	includes, ok := s.parseRunInclude(w, r)
	if !ok {
		return
	}

	got, err := s.cfg.RunRepo.GetRun(r.Context(), runID)
	if err != nil {
		if errors.Is(err, run.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "run_not_found",
				"no run with that id", map[string]any{"run_id": runID.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get run failed", map[string]any{"error": err.Error()})
		return
	}

	// Lineage projection (#6201): ONE viewer per request renders the links
	// through the request's direct-GET predicate. A visibility REJECTION (or a
	// missing / unreadable target) yields 200 with the link omitted and
	// flagged; a persistent ancestor read error that reaches the
	// campaign_link or dispatch_budget include below keeps that include's
	// fail-closed 503, whose body names only the read run. Every decision
	// below keeps reading the stored row got.
	viewer := s.newRunLineageViewer(r.Context())
	resp := viewer.response(got)
	if includes.campaignLink {
		// Opt-in and FAIL CLOSED: unlike the best-effort blocks below, a read
		// error answers 503 rather than omitting the block, because the host
		// dispatcher gates every spawn on this answer and an omitted or
		// guessed "unlinked" would admit a stage of a paused or cancelled
		// campaign.
		link, lerr := s.campaignLinkFor(r.Context(), got)
		if lerr != nil {
			s.writeError(w, r, http.StatusServiceUnavailable, "campaign_link_unavailable",
				"could not resolve the run's campaign membership; retry the read",
				map[string]any{"run_id": runID.String(), internalCauseKey: lerr.Error()})
			return
		}
		resp.CampaignLink = link
	}
	if includes.dispatchBudget {
		// Opt-in and FAIL CLOSED like campaign_link: the host dispatcher gates
		// every spawn on this verdict, so an undecided one answers 503
		// budget_check_failed rather than a guessed clear. The body carries
		// only the enumerated reason (and the verify-pass stages, which the
		// dispatcher still admits, approval condition D1); the raw cause is
		// logged here with the run id.
		verdict, berr := s.dispatchBudgetFor(r.Context(), got, time.Now())
		if berr != nil {
			var bce *budgetCheckError
			if !errors.As(berr, &bce) {
				bce = &budgetCheckError{Reason: budgetCheckLiveUnavailable, Err: berr}
			}
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"dispatch budget verdict undecided; answering 503 budget_check_failed",
				slog.String("run_id", runID.String()),
				slog.String("reason", bce.Reason),
				slog.String("error", errString(bce.Err)))
			details := map[string]any{"run_id": runID.String(), "reason": bce.Reason}
			if len(bce.VerifyPassStageIDs) > 0 {
				// Server-computed stage UUIDs only (never the raw cause, D5(c)):
				// the dispatcher spawns these verify-only passes even though
				// the budget verdict is undecided (D1).
				details["verify_pass_stage_ids"] = bce.VerifyPassStageIDs
			}
			s.writeError(w, r, http.StatusServiceUnavailable, budgetCheckFailedCode,
				"could not decide the run's blocking-budget dispatch verdict; retry the read",
				details)
			return
		}
		// override_run_id (#6201) names the binder run; it is blanked when
		// it names ANOTHER run the viewer does not admit (a hidden ancestor's
		// binding). The read run's own id is never looked up. The verdict
		// (exempt, budget_override) is unchanged.
		if verdict != nil && verdict.OverrideRunID != "" && verdict.OverrideRunID != got.ID.String() {
			if oid, perr := uuid.Parse(verdict.OverrideRunID); perr != nil || !viewer.admits(oid) {
				verdict.OverrideRunID = ""
			}
		}
		resp.DispatchBudget = verdict
	}
	// dispatch_hold (E110.50 / #5486) on the single-run read of a
	// NON-TERMINAL run only; the list route pays no per-row read. Best-effort:
	// a resolver error warn-logs and sets dispatch_hold_unavailable rather
	// than failing the read, because the host-dispatch marker re-checks the
	// hold fail closed. An INHERITED hold read by a run-bound mcp:run: caller
	// withholds the ancestor's reason and held_by (emptied): that text lives
	// on another run's chain, and the run-bound audit categories are readable
	// as same-run payload only (audit/categories.go). The held state,
	// held_run_id, held_at and audit_sequence stay when the ancestor is
	// visible to the caller (Visibility, below).
	//
	// until_merged (#4762): the read is the write-capable backstop
	// (resolveRunDispatchHold commits a due auto-clear or unsatisfiable
	// notice) only for runDispatchHoldReadWrites' caller; an anonymous, a
	// run-bound or an other-account caller reads the pure projection and
	// drives no write. A run-bound mcp:run: caller sees no until_merged
	// detail on an OWN or inherited hold: the targets name other runs, the
	// reason the run_dispatch_hold_set category is withheld from it whole
	// (reads.go).
	//
	// Watch-set holds (#5714, ADR-151 D2(a)): the same caller also sees no
	// setter (its seat id, campaign id and lineage-root delay_key name other
	// runs and seats), evidence_paths or expires_at on an OWN or inherited
	// hold. Those are the cross-run fields the run-anchored hold notice
	// carries only by audit_entry reference; the own hold's reason stays.
	//
	// Visibility (#6198): the hold is first projected through forViewer with
	// the request's rule (requestHoldViewer: could this caller GET the held
	// ancestor directly). An INHERITED hold from an ancestor the caller cannot
	// see renders as exactly {"held":true,"inherited":true}; the hold is never
	// dropped. The run-bound blanking above then applies to the visible copy
	// only (a no-op on the redacted one, whose MarshalJSON ignores the
	// fields), so a run-bound reader of a VISIBLE inherited hold still gets
	// reason "" and held_by "".
	if !got.State.IsTerminal() {
		id := IdentityFrom(r.Context())
		readHold := s.projectRunDispatchHold
		if runDispatchHoldReadWrites(id, got) {
			readHold = s.resolveRunDispatchHold
		}
		hold, herr := readHold(r.Context(), got)
		if herr != nil {
			s.cfg.Logger.Warn("dispatch hold read failed; reporting dispatch_hold_unavailable",
				"run_id", runID.String(), "error", herr.Error())
			resp.DispatchHoldUnavailable = true
		} else {
			hold = hold.forViewer(s.requestHoldViewer(r.Context()), viewer)
			if hold != nil && isRunBoundSubject(id.Subject) {
				if hold.Inherited {
					hold.Reason, hold.HeldBy = "", ""
				}
				hold.UntilMerged, hold.UntilMergedUnsatisfiable, hold.UntilMergedSatisfied = nil, nil, false
				hold.Setter, hold.EvidencePaths, hold.ExpiresAt = nil, nil, nil
			}
			resp.DispatchHold = hold
		}
		// all_stop (ADR-151 D5, #5710) on the same non-terminal single-run
		// read, keyed on the run's own account so an untenanted run reports
		// every partition's binding stop. Best-effort, like dispatch_hold.
		resp.AllStop, resp.AllStopUnavailable = s.allStopStatusBlock(r.Context(), id, got.AccountID, got.Repo)
	}
	// forge_base_url (E45.46 / #3463) on the single-run read ONLY — the
	// list endpoint deliberately omits it (no per-row registry read), and
	// the spawn-side helper relies on that asymmetry to insist on this
	// route. Best-effort ladder: the installation row's forge_base_url,
	// else the deployment default, else omitted; a resolver error warn-logs
	// and falls to the deployment default rather than failing the read.
	if resp.Forge == webhook.ForgeGitLab {
		resp.ForgeBaseURL = s.resolveRunForgeBaseURL(r.Context(), got)
	}
	// default_branch / default_branch_unresolved_reason (#4660) on the
	// single-run read ONLY: exactly one is set. A failed read reports the
	// named reason and never fails the GET. The list endpoint sets neither —
	// over N rows it would pay up to N forge reads, each capped by the
	// resolver's lookup timeout.
	if branch, berr := s.resolveRunDefaultBranch(r.Context(), got); berr != nil {
		reason, ok := defaultbranch.ReasonOf(berr)
		if !ok {
			reason = defaultbranch.ReasonLookupFailed
		}
		resp.DefaultBranchUnresolvedReason = string(reason)
	} else {
		resp.DefaultBranch = branch
	}
	// capabilities (#3628) on the single-run read ONLY, for the same reason
	// forge_base_url is: the list endpoint pays no per-row read. The slice is
	// guaranteed NON-NIL so an empty registry marshals as `[]` (positively no
	// feedback provider) rather than null, which is what lets a consumer tell
	// it apart from an absent block (undecidable).
	//
	// slice_integration (#4165) is orchestrator.SliceIntegrationUnavailable on
	// the run row this read loaded — the EXACT call guardDecomposedParentAcceptance
	// makes (nil-receiver safe, zero reads), so the MCP read side keys "no
	// integration authority" on the server gate's own predicate.
	sliceIntegrationReason := s.cfg.Orchestrator.SliceIntegrationUnavailable(got)
	resp.Capabilities = &runCapabilities{
		ProductFeedbackProviders: s.registeredFeedbackProviders(),
		SliceIntegration: &runSliceIntegration{
			Available: sliceIntegrationReason == "",
			Reason:    sliceIntegrationReason,
		},
	}
	// Attach the open-concern summary (#964) on the single-run read
	// ONLY — the list endpoint deliberately omits it (no N+1 concern
	// query per row). Best-effort: a concern-store failure warn-logs
	// and the field is omitted rather than failing the run read.
	// runConcerns / concernsRead feed the gate-precedent ladder below: a failed
	// (or unwired) concern read leaves a review gate's class undecidable, so
	// the ladder yields no block rather than a guessed class.
	fixups := s.resolveFixupAdvisory(r.Context(), got, nil, nil)
	var runConcerns []*concern.Concern
	concernsRead := false
	if s.cfg.ConcernRepo != nil {
		// ListByRun, not ListOpenByRun (E45.83 / #3618): the payload now reports
		// the retry-DISCARDED implement count alongside the open set, and both
		// come from ONE read. buildRunConcernsPayload derives the open set in Go
		// with concern.State.IsOpen() — the same predicate
		// ListOpenReviewConcernsByRun's WHERE clause duplicates, over the same
		// ORDER BY — so the emitted open set and its order are unchanged
		// (pinned by runs_get_test.go's derived-vs-ListOpenByRun equality
		// assertion). Cost: every concern row for the run rather than the open
		// ones, bounded by reviewer output on one run, on the single-run read
		// only.
		all, cerr := s.cfg.ConcernRepo.ListByRun(r.Context(), runID)
		if cerr != nil {
			s.cfg.Logger.Warn("list concerns failed; omitting concerns block",
				"run_id", runID.String(), "error", cerr.Error())
		} else {
			// Condition-claim markers (E64.77 / #3318). Gated on the open set
			// containing at least one PLAN-stage concern: an approval's claim set
			// contains only plan-stage ids, so a run with no open plan concerns
			// would pay an audit read to build an empty set. That gate is a pure
			// PERFORMANCE guard with no behavioural signature — the markers are
			// identical with or without it — and is deliberately NOT claimed as a
			// control. Best-effort exactly like the surrounding blocks:
			// loadApprovalConcernClaims warn-logs and returns nil on any failure,
			// so the markers are simply absent. The concerns block itself must
			// NEVER become absent because of this — presence stays authoritative
			// (#3043).
			var claimed map[uuid.UUID]struct{}
			hasOpenPlanConcern := false
			for _, c := range all {
				// The OPEN predicate stays part of this gate: `all` now carries
				// settled rows too, and a run whose only plan concerns are settled
				// must not pay the audit read (pre-#3618 behaviour).
				if c.StageKind == concern.StageKindPlan && c.State.IsOpen() {
					hasOpenPlanConcern = true
					break
				}
			}
			if hasOpenPlanConcern {
				if claims := s.loadApprovalConcernClaims(r.Context(), runID); claims != nil {
					claimed = make(map[uuid.UUID]struct{}, len(claims.ConcernIDs))
					for _, raw := range claims.ConcernIDs {
						if cid, perr := uuid.Parse(raw); perr == nil {
							claimed[cid] = struct{}{}
						}
					}
				}
			}
			resp.Concerns = fixups.buildRunConcernsPayload(all, claimed)
			runConcerns, concernsRead = all, true
		}
	}
	resp.fixupReadView = fixups.readView(runConcerns)
	// Drive read surfaces (#1023): auto_advanced + next_action +
	// derived_status, distilled from the run's run_auto_advanced audit
	// entries. Single-run read ONLY (same posture as Concerns — no
	// per-row audit query on the list endpoint), gated on the run's
	// Drive flag so non-drive runs never pay the audit read. Best-
	// effort: a read failure warn-logs and the fields are omitted
	// rather than failing the run read.
	if got.Drive && s.cfg.AuditRepo != nil {
		entries, derr := s.cfg.AuditRepo.ListForRunByCategory(r.Context(), runID, drive.Category)
		if derr != nil {
			s.cfg.Logger.Warn("list run_auto_advanced failed; omitting drive surfaces",
				"run_id", runID.String(), "error", derr.Error())
		} else {
			// Stage rows drive the host-dispatch next_action staleness
			// suppression (#1961). Best-effort: a list failure warn-logs and passes
			// nil, so applyDriveSurfaces fails OPEN to today's surface (display-only).
			stages, serr := s.cfg.RunRepo.ListStagesForRun(r.Context(), runID)
			if serr != nil {
				s.cfg.Logger.Warn("list stages failed; next_action staleness suppression disabled (fail-open)",
					"run_id", runID.String(), "error", serr.Error())
				stages = nil
			}
			// The dispatcher-queued map (#5267) is best-effort too: every read
			// degrade yields nil, which fails OPEN to the #1961 surface.
			applyDriveSurfaces(&resp, got, entries, stages, s.hostDispatcherQueuedStages(r.Context(), got, stages))
		}
	}
	// Delegation surface (ADR-040 / #1026): evaluated on the single-run
	// read ONLY, same posture as Concerns. Omitted (nil) when the run's
	// spec declares no operator_agent block, on terminal runs, and
	// best-effort on any evaluation failure.
	resp.Delegation = s.buildDelegationPayload(r.Context(), got)
	// slice_depends_on (E48.99 / #2546): the decomposed child's declared
	// dependency slice indices, resolved from the parent's approved plan — the
	// same authority the host-dispatch wave-order guard reads. Single-run read
	// ONLY (the list endpoint never pays the per-row plan load: the deliberate
	// no-N+1 split). Best-effort, same posture as Concerns / Delegation: a
	// resolve error warn-logs and omits the field rather than failing the read;
	// a run that is not a resolvable fan-out child leaves it nil.
	// Withheld when decomposed_from is redacted (#6201): the indices are read
	// from the hidden parent's plan.
	if !resp.DecomposedFromRedacted {
		if deps, resolved, derr := s.resolveSliceDependencies(r.Context(), got); derr != nil {
			s.cfg.Logger.Warn("resolve slice dependencies failed; omitting slice_depends_on",
				"run_id", runID.String(), "error", derr.Error())
		} else if resolved {
			resp.SliceDependsOn = deps
		}
	}
	// Escalations surface (E53.4 / #2227): single-run read ONLY, same posture
	// as Delegation. Omitted (nil) when the workflow declares no escalations
	// (ZERO extra reads on that path), when none fired, or when the evaluation
	// could not run — the READ is best-effort even though the two GATES that
	// consume the same resolver fail closed, because omitting a legibility
	// surface withholds information while failing the read would withhold the
	// whole run.
	resp.Escalations = s.buildEscalationsPayload(r.Context(), got)
	// Gate precedent (E75.4 / #3732): single-run read ONLY, best-effort —
	// nil (omitted) when no human gate is open or the computation degrades.
	resp.Precedent = s.gatePrecedentFor(r.Context(), got, runConcerns, concernsRead)
	// Divergence question (E75.5 / #3733): single-run read ONLY, best-effort.
	resp.Divergence = s.openDivergenceFor(r.Context(), got)
	// Lineage-completion signal (E22.X / #1137): single-run read ONLY,
	// same posture as Concerns. Omitted (nil) when no run repo is wired
	// or the child-graph read fails (best-effort).
	// Withheld when decomposed_from is redacted (#6201): it is derived from the
	// hidden parent's child graph.
	if !resp.DecomposedFromRedacted {
		resp.LineageComplete = s.lineageComplete(r.Context(), got)
	}
	// Fix-up model surface (#1164): single-run read ONLY (same posture as
	// Concerns — no per-row audit query on the list endpoint). Distilled from
	// the run's newest stage_fixup_triggered entry's pinned model; nil (field
	// omitted) when the run has had no fix-up or the pin predates #1164.
	resp.FixupModel = s.fixupModelForRun(r.Context(), runID)
	// Security-findings surface (#1096): single-run read ONLY (same posture
	// as Concerns / FixupModel — no per-row audit query on the list
	// endpoint). Distilled from the run's newest implement_security_findings
	// entry; nil (field omitted) when the run has no findings, the read
	// fails (best-effort — warn and omit, never fail the read), or no audit
	// repo is wired.
	resp.SecurityFindings = s.securityFindingsForRun(r.Context(), runID)
	// Live-validation walk surface (#2045): single-run read ONLY (same posture
	// as Concerns / SecurityFindings — no per-row audit query on the list
	// endpoint). Distilled from the run's newest live_validation walk marker;
	// nil (field omitted) when the run's approved plan carried no marked
	// criterion or the read fails (best-effort — warn and omit).
	resp.LiveValidation = s.liveValidationForRun(r.Context(), runID)
	// Stale-review surface (#3655): single-run read ONLY, same best-effort
	// posture — nil (field omitted) when no un-superseded mismatch exists.
	resp.ReviewHeadMismatch = s.reviewHeadMismatchForRun(r.Context(), runID)
	resp.FanInVerifyUnavailable = s.fanInVerifyUnavailableForRun(r.Context(), runID)
	if concernsRead {
		resp.WaiveProposals = s.waiveProposalsForRun(r.Context(), runID, runConcerns)
	}
	// Review-authority surface (E53.2 / #2225): single-run read ONLY (same
	// posture as Concerns / Delegation — no per-row spec parse on the list
	// endpoint). A pure projection of the run's cached workflow spec; nil
	// (field omitted) when the run carries no cached spec, the spec fails to
	// parse, or it declares no reviewers block anywhere.
	resp.ReviewAuthority = s.buildReviewAuthorityPayload(got)
	// Declared per-stage permissions surface (E53.5 / #2228): single-run read
	// ONLY (same posture as ReviewAuthority — a pure projection of the run's
	// cached workflow spec). DECLARATION-ONLY; nil (field omitted) when the run
	// carries no cached spec, the spec fails to parse, or no stage declares a
	// permissions/egress block.
	resp.Permissions = s.buildStagePermissionsSurface(got)
	// Completion-refusal surface (E64.2 / #3083): single-run read ONLY (same
	// posture as Concerns / SecurityFindings — no per-row stage + audit reads on
	// the list endpoint). nil (field omitted) for any run that is not `running`,
	// a running run whose stages are all terminal, or when a read fails
	// (best-effort — warn and omit, never fail the read).
	resp.CompletionBlocked = s.completionBlockedForRun(r.Context(), got)
	// Merge-candidate queue surface (ADR-092 / E83.85 / #4200): single-run
	// read ONLY, best-effort — a store read error warn-logs and omits the
	// block rather than failing the read.
	if mcq, qerr := s.mergeCandidateQueuePayloadForCaller(r.Context(), runID, headOfLineWireRefusalVisible(IdentityFrom(r.Context()))); qerr != nil {
		s.cfg.Logger.Warn("read merge-candidate queue entry failed; omitting merge_candidate_queue",
			"run_id", runID.String(), "error", qerr.Error())
	} else {
		resp.MergeCandidateQueue = mcq
	}
	// Merge-queue ejection (ADR-093 D4 / #4297): single-run read ONLY,
	// best-effort with the same posture as merge_candidate_queue.
	if ej, eerr := s.mergeQueueEjectionFor(r.Context(), runID); eerr != nil {
		s.cfg.Logger.Warn("read merge-queue ejection failed; omitting merge_queue_ejection",
			"run_id", runID.String(), "error", eerr.Error())
	} else {
		resp.MergeQueueEjection = ej
	}
	// Verify-only re-run signal (E86.54 / #4391): single-run read ONLY,
	// best-effort with the same posture as merge_candidate_queue.
	if rerun, rerr := s.mergeCandidateRerunSignalFor(r.Context(), got); rerr != nil {
		s.cfg.Logger.Warn("read merge-candidate re-run signal failed; omitting merge_candidate_rerun",
			"run_id", runID.String(), "error", rerr.Error())
	} else {
		resp.MergeCandidateRerun = rerun
	}
	// Merge-candidate staleness (E85.4 / #4147): single-run read ONLY,
	// best-effort with the same posture as merge_candidate_rerun.
	if stale, serr := s.mergeCandidateStalenessFor(r.Context(), got); serr != nil {
		s.cfg.Logger.Warn("read merge-candidate staleness failed; omitting merge_candidate_staleness",
			"run_id", runID.String(), "error", serr.Error())
	} else {
		resp.MergeCandidateStaleness = stale
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// runIncludeCampaignLink is a GET /v0/runs/{run_id} include value (E88.2 /
// #4526); runIncludeDispatchBudget (dispatch_budget.go) is the other.
const runIncludeCampaignLink = "campaign_link"

// Campaign-link statuses served under include=campaign_link.
const (
	campaignLinkLinked     = "linked"
	campaignLinkUnlinked   = "unlinked"
	campaignLinkUnresolved = "unresolved"
)

// campaignLinkNotInAccount is the unresolved reason when a linked campaign is
// stamped with an account other than the caller's: the campaign is withheld,
// and the answer is unresolved (never unlinked) so a consumer gating on it
// fails closed.
const campaignLinkNotInAccount = "campaign_not_in_account"

// campaignLinkPayload is the include=campaign_link block (E88.2 / #4526): the
// run's campaign membership, resolved server-side through the same ancestry
// walk the dispatch hold uses (a decomposition child or follow-up run resolves
// through its parent), and each linked campaign's state. The MCP client mirror
// decodes this block; the json tags MUST byte-match its counterpart.
type campaignLinkPayload struct {
	// Status is linked | unlinked | unresolved.
	Status string `json:"status"`
	// Reason names why the link is unresolved (missing_parent, cycle,
	// depth_exceeded, campaign_not_in_account); omitted otherwise.
	Reason string `json:"reason,omitempty"`
	// Campaigns lists each linked campaign visible to the caller; always
	// present (an empty array when none) so a consumer never mistakes an
	// absent list for an unread one.
	Campaigns []campaignLinkEntry `json:"campaigns"`
}

// campaignLinkEntry is one linked campaign item and its campaign's state.
type campaignLinkEntry struct {
	CampaignID uuid.UUID `json:"campaign_id"`
	ItemID     uuid.UUID `json:"item_id"`
	State      string    `json:"state"`
}

// runIncludes is the set of GET /v0/runs/{run_id} include values requested.
type runIncludes struct {
	campaignLink   bool
	dispatchBudget bool
}

// runIncludeAllowed lists every GET /v0/runs/{run_id} include value, in the
// order a refusal names them.
var runIncludeAllowed = []string{runIncludeCampaignLink, runIncludeDispatchBudget}

// parseRunInclude validates GET /v0/runs/{run_id}'s include query (E88.2 /
// #4526, #5473) and reports which values were requested. Every value
// (repeated or comma-separated) must be campaign_link or dispatch_budget, else
// 400 validation_failed naming both. Either value is refused 403
// run_token_forbidden for a run-bound mcp:run: subject, and the message names
// the refused value(s): a stage agent has no use for campaign membership or
// the dispatcher's budget verdict, and both reads walk runs outside the
// token's own run. Returns false when it wrote a refusal.
func (s *Server) parseRunInclude(w http.ResponseWriter, r *http.Request) (runIncludes, bool) {
	var out runIncludes
	values, present := r.URL.Query()["include"]
	if !present {
		return out, true
	}
	for _, v := range values {
		for _, tok := range strings.Split(v, ",") {
			switch strings.TrimSpace(tok) {
			case runIncludeCampaignLink:
				out.campaignLink = true
			case runIncludeDispatchBudget:
				out.dispatchBudget = true
			default:
				s.writeError(w, r, http.StatusBadRequest, "validation_failed",
					"include must be campaign_link or dispatch_budget",
					map[string]any{"field": "include", "got": v, "allowed": runIncludeAllowed})
				return runIncludes{}, false
			}
		}
	}
	if strings.HasPrefix(IdentityFrom(r.Context()).Subject, "mcp:run:") {
		var refused []string
		if out.campaignLink {
			refused = append(refused, runIncludeCampaignLink)
		}
		if out.dispatchBudget {
			refused = append(refused, runIncludeDispatchBudget)
		}
		s.writeError(w, r, http.StatusForbidden, "run_token_forbidden",
			"a run-bound token cannot read include="+strings.Join(refused, ",")+"; use an operator or host-dispatcher token",
			map[string]any{"field": "include"})
		return runIncludes{}, false
	}
	return out, true
}

// campaignLinkFor resolves the include=campaign_link block for got (E88.2 /
// #4526). It reuses resolveCampaignAncestry, so membership resolves through
// DecomposedFrom / ParentRunID exactly as the dispatch hold does. An
// unresolvable walk (missing parent, cycle, depth) is status unresolved with
// the walk's reason. Each linked campaign is returned only when it is in the
// caller's account (or untenanted, the enforceCampaignAccount NULL-allow
// posture); a campaign stamped with another account is withheld and the
// status is unresolved (campaign_not_in_account), never unlinked. Any read
// error (no campaign repository, the item list, an ancestor run, the campaign
// or its account) is returned, which the handler answers 503 — never a guessed
// unlinked.
func (s *Server) campaignLinkFor(ctx context.Context, got *run.Run) (*campaignLinkPayload, error) {
	if s.cfg.CampaignRepo == nil {
		return nil, errors.New("campaign repository unconfigured")
	}
	anc, err := s.resolveCampaignAncestry(ctx, got)
	if err != nil {
		return nil, err
	}
	out := &campaignLinkPayload{Campaigns: []campaignLinkEntry{}}
	if anc.unresolved != "" {
		out.Status = campaignLinkUnresolved
		out.Reason = anc.unresolved
		return out, nil
	}
	if len(anc.items) == 0 {
		out.Status = campaignLinkUnlinked
		return out, nil
	}
	callerAccount := IdentityFrom(ctx).AccountID
	withheld := false
	for _, it := range anc.items {
		acct, aerr := s.cfg.CampaignRepo.GetCampaignAccountID(ctx, it.CampaignID)
		if aerr != nil {
			return nil, fmt.Errorf("read campaign %s account: %w", it.CampaignID, aerr)
		}
		if acct != "" && acct != callerAccount {
			withheld = true
			continue
		}
		c, cerr := s.cfg.CampaignRepo.GetCampaign(ctx, it.CampaignID)
		if cerr != nil {
			return nil, fmt.Errorf("read campaign %s: %w", it.CampaignID, cerr)
		}
		out.Campaigns = append(out.Campaigns, campaignLinkEntry{
			CampaignID: it.CampaignID,
			ItemID:     it.ID,
			State:      string(c.State),
		})
	}
	if withheld {
		out.Status = campaignLinkUnresolved
		out.Reason = campaignLinkNotInAccount
		return out, nil
	}
	out.Status = campaignLinkLinked
	return out, nil
}

// completionBlockedForRun names the stage stopping a `running` run from
// completing, and whether the merge-supersede sweep can move it (E64.2 /
// #3083).
//
// The blocker is the LOWEST-sequence non-terminal stage — the run's own stage
// order, so the answer is stable across calls and names the stage an operator
// would reach for first.
//
// Recovery DISCRIMINATES across THREE arms (E64.40 / #3151), all requiring the
// blocker's (type, state) to be a row of the DEFAULT-DENY run.MergeSupersedable
// pair table:
//
//   - `reconcile-merge` when the run's PR is observably merged (the same
//     pr_merged / post_merge_observed / merge_observation_recorded evidence
//     handleReconcileMerge's own precondition reads — both call
//     runPRObservablyMerged, so surface and verb can never disagree).
//   - `record-merge-observation` when the evidence read SUCCEEDED with NO merge
//     evidence AND the run carries a PR URL that resolves under its forge family
//     (resolveObservationTarget). The observe verb records the merge off the
//     forge; recovery then flips to reconcile-merge. This mirrors ONLY the
//     verb's CHAIN-LOCAL preconditions — it deliberately does NOT re-check the
//     forge-side rungs (is the PR actually merged, does it carry a SHA and a
//     timestamp), because a GET must not perform a forge read. So the surface
//     can name the verb and the verb can still refuse with pr_not_merged; that
//     residual is the honest cost of the no-forge-read constraint and is
//     strictly better than `none`, which names no verb for a shape where one
//     applies.
//   - `none` for every other blocker — `running`, `dispatched`,
//     `awaiting_children`, the deploy park states, `awaiting_scope_decision`, an
//     admissible park with no PR URL or an unresolvable/mismatched one, and (per
//     below) an evidence-read failure — with a Reason naming the state.
//
// Best-effort: a stage-list failure warn-logs and omits the field. A merge-
// evidence read failure does NOT omit the field — it FAILS CLOSED to `none`
// (never advertise a verb we cannot confirm applies — including the new observe
// verb) and still names the blocking stage, the half of the answer that does not
// depend on the chain.
func (s *Server) completionBlockedForRun(ctx context.Context, got *run.Run) *runCompletionBlockedPayload {
	if got == nil || got.State != run.StateRunning || s.cfg.RunRepo == nil {
		return nil
	}
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, got.ID)
	if err != nil {
		s.cfg.Logger.Warn("list stages failed; omitting completion_blocked block",
			"run_id", got.ID.String(), "error", err.Error())
		return nil
	}
	var blocker *run.Stage
	for _, st := range stages {
		if st == nil || st.State.IsTerminal() {
			continue
		}
		if blocker == nil || st.Sequence < blocker.Sequence {
			blocker = st
		}
	}
	if blocker == nil {
		return nil
	}

	out := &runCompletionBlockedPayload{
		StageID:    blocker.ID.String(),
		StageType:  string(blocker.Type),
		StageState: string(blocker.State),
		Recovery:   completionBlockedRecoveryNone,
	}
	if !run.MergeSupersedable(blocker.Type, blocker.State) {
		out.Reason = fmt.Sprintf(
			"the run cannot complete while stage %s is in state %q: %q is not a merge-supersedable park, so the stage must run, settle or be cancelled",
			blocker.Type, blocker.State, blocker.State)
		return out
	}
	merged := false
	evidenceReadOK := false
	if s.cfg.AuditRepo != nil {
		if m, merr := s.runPRObservablyMerged(ctx, got.ID); merr != nil {
			s.cfg.Logger.Warn("read merge observation failed; completion_blocked recovery degraded to none",
				"run_id", got.ID.String(), "error", merr.Error())
		} else {
			merged = m
			evidenceReadOK = true
		}
	}
	if merged {
		out.Recovery = completionBlockedRecoveryReconcileMerge
		out.Reason = fmt.Sprintf(
			"the merge made stage %s (parked at %q) unreachable; POST /v0/runs/{run_id}/reconcile-merge supersedes it and completes the run",
			blocker.Type, blocker.State)
		return out
	}
	// The evidence read SUCCEEDED with no merge on the chain. If the run carries
	// a PR URL that resolves under its forge family, the observe verb can record
	// the merge off the forge — name it so the operator observes FIRST, then
	// reconciles. An evidence-read FAILURE never reaches here (evidenceReadOK is
	// false), so an unknown chain fails closed to `none` below.
	if evidenceReadOK {
		if _, _, _, reason := resolveObservationTarget(got); reason == obsTargetOK {
			out.Recovery = completionBlockedRecoveryRecordMergeObservation
			out.Reason = fmt.Sprintf(
				"the run cannot complete while stage %s is parked at %q, and this run's pull request merge has not been observed yet; POST /v0/runs/{run_id}/record-merge-observation records it off the forge, after which reconcile-merge completes the run",
				blocker.Type, blocker.State)
			return out
		}
	}
	out.Reason = fmt.Sprintf(
		"the run cannot complete while stage %s is parked at %q, and this run's pull request is not observably merged, so no reconcile applies yet",
		blocker.Type, blocker.State)
	return out
}

// securityFindingsForRun distills the run's unresolved high-severity
// code-scanning findings (#1096) from the newest implement_security_findings
// audit entry recorded ABOVE the latest stage_fixup_triggered floor — the same
// floor the merge gate (auditcomplete.securityFindingsRule) applies. The floor
// is load-bearing: the webhook writer records no clean marker entry when a
// post-fixup re-scan comes back clean, so the floor is what lets a clean
// re-scan clear the surface (the newest in-window entry then carries no
// findings, or there is none). Returns nil — the security_findings field is
// omitted — when the AuditRepo is unconfigured, either lookup fails
// (warn-logged, best-effort), the run has had no scan, every scan predates the
// latest fix-up, or the newest in-window entry carries no findings. A read
// failure degrades to omitted rather than failing the run read, matching the
// Concerns / drive-surface posture.
func (s *Server) securityFindingsForRun(ctx context.Context, runID uuid.UUID) []securityFindingPayload {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, securityscan.AuditCategorySecurityFindings)
	if err != nil {
		s.cfg.Logger.Warn("list security findings failed; omitting security_findings block",
			"run_id", runID.String(), "error", err.Error())
		return nil
	}
	if len(entries) == 0 {
		return nil
	}
	// Floor on the latest fix-up, exactly as the merge gate
	// (auditcomplete.securityFindingsRule) does: a securityscan entry
	// recorded before the most recent stage_fixup_triggered is stale (the
	// fix-up may have resolved it), so the current scan is the newest entry
	// recorded ABOVE that floor. This matters because the webhook writer
	// (codescanning.go recordSecurityScan) deliberately records NO clean
	// marker entry in the post-fixup-clean path — so "newest overall" would
	// still be the pre-fixup dirty entry even after a clean re-scan cleared
	// the gate, surfacing a resolved finding (#1096). A floor-read failure
	// degrades to an omitted field (best-effort), matching the posture above.
	floorSeq, ferr := s.latestFixupSequenceForRun(ctx, runID)
	if ferr != nil {
		s.cfg.Logger.Warn("list fixup markers failed; omitting security_findings block",
			"run_id", runID.String(), "error", ferr.Error())
		return nil
	}
	newestIdx := -1
	for i := range entries {
		if entries[i].Sequence > floorSeq {
			newestIdx = i
		}
	}
	if newestIdx == -1 {
		// Every recorded scan predates the latest fix-up: the clean re-scan
		// either cleared the findings (no marker written) or has not landed
		// yet. Omit — the gate floors identically.
		return nil
	}
	newest := entries[newestIdx]
	var payload securityFindingsAuditPayload
	if err := json.Unmarshal(newest.Payload, &payload); err != nil {
		// A corrupt/undecodable payload degrades to omitted rather than
		// surfacing a half-decoded list — the gate (slice 3) is the
		// authoritative fail-open signal; the surface stays quiet.
		s.cfg.Logger.Warn("decode security findings payload failed; omitting security_findings block",
			"run_id", runID.String(), "error", err.Error())
		return nil
	}
	if len(payload.Findings) == 0 {
		return nil
	}
	out := make([]securityFindingPayload, 0, len(payload.Findings))
	for _, f := range payload.Findings {
		out = append(out, securityFindingPayload{
			Number:      f.Number,
			RuleID:      f.RuleID,
			Description: f.Description,
			Severity:    f.Severity,
			State:       f.State,
			Path:        f.Path,
			StartLine:   f.StartLine,
			HTMLURL:     f.HTMLURL,
		})
	}
	return out
}

// latestFixupSequenceForRun returns the audit sequence of the most-recent
// stage_fixup_triggered entry for the run, or 0 when none has been recorded
// (no fix-up yet → floor 0, so every securityscan entry is in-window). Run-
// scoped (any stage's fix-up), mirroring auditcomplete.latestFixupSequence so
// the run-status surface and the merge gate floor identically (#1096).
func (s *Server) latestFixupSequenceForRun(ctx context.Context, runID uuid.UUID) (int64, error) {
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageFixupTriggered)
	if err != nil {
		return 0, err
	}
	var latest int64
	for _, e := range entries {
		if e.Sequence > latest {
			latest = e.Sequence
		}
	}
	return latest, nil
}

// fixupModelForRun distills the run's most-recent fix-up model pin (#1164)
// from the newest stage_fixup_triggered audit entry. Returns nil — the
// fixup_model field is omitted — when the AuditRepo is unconfigured, the
// lookup fails, the run has had no fix-up, the payload is undecodable, or the
// entry predates #1164 (no fixup_model key written). Distinguishes a
// present-but-empty pin (surfaced verbatim) from an absent key (nil) by key
// presence, matching fixupResolvedModelFromAudit.
func (s *Server) fixupModelForRun(ctx context.Context, runID uuid.UUID) *runFixupModelPayload {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageFixupTriggered)
	if err != nil || len(entries) == 0 {
		return nil
	}
	// Newest wins: ListForRunByCategory returns sequence-ascending order, so
	// the last entry is the most-recent fix-up pass across the run.
	newest := entries[len(entries)-1]
	var probe struct {
		// Pointer so a present-but-empty pin is distinguishable from a
		// pre-#1164 entry that carried no fixup_model key.
		FixupModel       *string `json:"fixup_model"`
		FixupModelSource string  `json:"fixup_model_source"`
		PassOrdinal      int     `json:"pass_ordinal"`
	}
	if err := json.Unmarshal(newest.Payload, &probe); err != nil {
		return nil
	}
	if probe.FixupModel == nil {
		return nil
	}
	return &runFixupModelPayload{
		Model:       *probe.FixupModel,
		Source:      probe.FixupModelSource,
		PassOrdinal: probe.PassOrdinal,
	}
}

// buildDelegationPayload evaluates the run's operator_agent delegation
// conditions (ADR-040 / #1026) for the single-run read. Returns nil —
// the field is omitted — when the run is terminal, carries no cached
// workflow spec (legacy rows), resolves no effective operator_agent
// block (fail-closed: nothing is delegated), the evaluator's
// repositories aren't wired, or the evaluation fails (best-effort,
// mirroring the Concerns / drive-surfaces degradation: warn-log and
// omit, never fail the read).
func (s *Server) buildDelegationPayload(ctx context.Context, runRow *run.Run) *runDelegationPayload {
	if runRow.State.IsTerminal() || len(runRow.WorkflowSpec) == 0 {
		return nil
	}
	if s.cfg.RunRepo == nil || s.cfg.ConcernRepo == nil || s.cfg.AuditRepo == nil {
		return nil
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.Warn("delegation: parse workflow spec failed; omitting delegation block",
			"run_id", runRow.ID.String(), "error", err.Error())
		return nil
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		s.cfg.Logger.Warn("delegation: workflow not in cached spec; omitting delegation block",
			"run_id", runRow.ID.String(), "workflow_id", runRow.WorkflowID)
		return nil
	}
	// The escalation resolver is REQUIRED at construction (E53.4 / #2227): an
	// evaluator that cannot clamp the `max_autonomy` ceiling would surface an
	// unclamped matrix here, showing an operator `auto` on a class a fired
	// escalation has restricted. A constructor error reuses this function's
	// existing degradation — warn-log and omit the block.
	ev, err := delegation.NewEvaluator(s.cfg.RunRepo, s.cfg.ConcernRepo, s.cfg.AuditRepo, s.escalationResolver())
	if err != nil {
		s.cfg.Logger.Warn("delegation: build evaluator failed; omitting delegation block",
			"run_id", runRow.ID.String(), "error", err.Error())
		return nil
	}
	// No campaign context on the single-run read: pass a nil campaign
	// override so resolution falls through to the workflow contract.
	res, err := ev.Evaluate(ctx, runRow, &wf, nil)
	if err != nil {
		s.cfg.Logger.Warn("delegation: evaluate failed; omitting delegation block",
			"run_id", runRow.ID.String(), "error", err.Error())
		return nil
	}
	if res == nil {
		return nil
	}
	return delegationPayloadFrom(res, specVersionMajor(parsed.Version))
}

// buildReviewAuthorityPayload projects the run's cached workflow spec onto
// the per-stage review-authority surface (E53.2 / #2225): one entry per stage
// that declares a reviewers block, carrying the resolved mode and provenance
// from planreview.ResolveAuthorityWithSource. Unlike buildDelegationPayload it
// is a PURE spec projection — it wires no repositories and is NOT suppressed on
// a terminal run (an operator still reads which mode governed). Returns nil —
// the field is omitted — when the run carries no cached spec (legacy rows), the
// spec fails to parse (warn-logged, best-effort, never fails the read), the
// workflow is missing from the cached spec, or no stage declares a reviewers
// block (so a run whose spec declares none keeps a byte-identical response).
func (s *Server) buildReviewAuthorityPayload(runRow *run.Run) []runReviewAuthorityPayload {
	if len(runRow.WorkflowSpec) == 0 {
		return nil
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.Warn("review_authority: parse workflow spec failed; omitting review_authority block",
			"run_id", runRow.ID.String(), "error", err.Error())
		return nil
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		s.cfg.Logger.Warn("review_authority: workflow not in cached spec; omitting review_authority block",
			"run_id", runRow.ID.String(), "workflow_id", runRow.WorkflowID)
		return nil
	}
	var out []runReviewAuthorityPayload
	for _, st := range wf.Stages {
		if st.Reviewers == nil {
			continue
		}
		mode, source := planreview.ResolveAuthorityWithSource(*st.Reviewers)
		out = append(out, runReviewAuthorityPayload{
			Stage:     st.ID,
			StageType: string(st.Type),
			Authority: string(mode),
			Source:    string(source),
		})
	}
	return out
}

// buildStagePermissionsPayloads projects a parsed workflow's stages onto the
// per-stage permissions surface (E53.5 / #2228): one entry per stage declaring
// a `permissions` or `egress` block (permissions.network is normalized INTO
// Egress at parse time, so a stage declaring the new spelling has a non-nil
// Egress here). DECLARATION-ONLY — validated, audited and surfaced but not
// enforced until E51 #2133. Each entry's Enforced flag is the HONEST per-entry
// qualifier (operator condition 3): true only for an AGENT-executor acceptance
// stage's network declaration, whose allow-list the runner's default-deny egress
// proxy enforces today by constraining that agent's egress; false everywhere else
// — a non-agent acceptance stage runs no agent through the proxy — and for
// write/shell always. Returns nil when no
// stage declares either block, so a workflow declaring none produces a
// byte-identical (absent) surface. Shared by the run-status read and the
// once-per-run audit emit so the two cannot describe one declaration
// differently.
func buildStagePermissionsPayloads(wf spec.Workflow) []runStagePermissionsPayload {
	var out []runStagePermissionsPayload
	for _, st := range wf.Stages {
		if st.Egress == nil && st.Permissions == nil {
			continue
		}
		entry := runStagePermissionsPayload{
			StageID:   st.ID,
			StageType: string(st.Type),
		}
		if st.Egress != nil {
			entry.Network = st.Egress.TargetHosts
		}
		if st.Permissions != nil {
			entry.Write = st.Permissions.Write
			entry.Shell = string(st.Permissions.Shell)
		}
		// Enforced is true ONLY when the runner's default-deny egress proxy
		// actually constrains an agent's egress for this declaration: an
		// acceptance stage, declaring egress, whose executor is the AGENT branch.
		// The proxy constrains that AGENT (acceptenv points HTTP(S)_PROXY at it
		// before the agent spawn) — a human or delegate acceptance stage runs no
		// agent through the proxy, so its network allow-list enforces nothing and
		// claiming enforced:true would LIE on a security-sensitive declaration
		// (fix-up: high/security). At major >= 2 the validator already rejects
		// egress on a non-agent executor, but this projection runs on every
		// major (a v0/v1 acceptance stage may pair a human executor with
		// egress), so the guard makes the surface honest by construction here.
		entry.Enforced = st.Type == spec.StageTypeAcceptance && st.Egress != nil && st.Executor.Agent != ""
		if entry.Enforced {
			entry.Note = "network allow-list enforced today by the runner's default-deny egress proxy; write/shell are declaration-only, not enforced until E51 (#2133)"
		} else {
			entry.Note = "declaration-only; validated, audited and surfaced but not enforced until E51 (#2133)"
		}
		out = append(out, entry)
	}
	return out
}

// buildStagePermissionsSurface projects the run's cached workflow spec onto the
// per-stage permissions read surface (E53.5 / #2228), same single-read posture
// as buildReviewAuthorityPayload: a pure spec projection, not suppressed on a
// terminal run. Returns nil — the field is omitted — when the run carries no
// cached spec, the spec fails to parse (warn-logged, best-effort), the workflow
// is missing, or no stage declares a permissions/egress block.
func (s *Server) buildStagePermissionsSurface(runRow *run.Run) []runStagePermissionsPayload {
	if len(runRow.WorkflowSpec) == 0 {
		return nil
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.Warn("permissions: parse workflow spec failed; omitting permissions block",
			"run_id", runRow.ID.String(), "error", err.Error())
		return nil
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		s.cfg.Logger.Warn("permissions: workflow not in cached spec; omitting permissions block",
			"run_id", runRow.ID.String(), "workflow_id", runRow.WorkflowID)
		return nil
	}
	return buildStagePermissionsPayloads(wf)
}

// emitStagePermissionsDeclared records the run's declared per-stage
// permissions/egress ONCE at creation (E53.5 / #2228) — the deterministic
// once-per-run point. DECLARATION-ONLY (feature-level enforced:false) and
// best-effort: a legibility surface must never fail run creation, so an
// AppendChained failure warn-logs and returns. No-op when the workflow declares
// no permissions/egress block anywhere, so a run whose spec declares none
// appends nothing and its audit stream stays byte-identical.
func (s *Server) emitStagePermissionsDeclared(ctx context.Context, runID uuid.UUID, wf spec.Workflow) {
	if s.cfg.AuditRepo == nil {
		return
	}
	stages := buildStagePermissionsPayloads(wf)
	if len(stages) == 0 {
		return
	}
	payload, err := json.Marshal(stagePermissionsAuditPayload{
		Enforced:             false,
		EnforcementTrackedBy: "#2133",
		Stages:               stages,
	})
	if err != nil {
		s.cfg.Logger.Warn("permissions: marshal stage_permissions_declared payload failed; audit entry omitted",
			"run_id", runID.String(), "error", err.Error())
		return
	}
	systemKind := audit.ActorSystem
	if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		Timestamp: time.Now().UTC(),
		Category:  "stage_permissions_declared",
		ActorKind: &systemKind,
		Payload:   payload,
	}); aerr != nil {
		s.cfg.Logger.Warn("permissions: append stage_permissions_declared failed; legibility surface omitted",
			"run_id", runID.String(), "error", aerr.Error())
	}
}

// specVersionMajor parses a workflow spec version string's major component
// the way spec.ParseBytes' schema routing does. A missing / unparseable
// version yields 0 — the v0 answer, which is also the fail-closed one here:
// the workflow-v2-only payload fields stay omitted.
func specVersionMajor(version string) int {
	majorPart := version
	if idx := strings.IndexByte(majorPart, '.'); idx >= 0 {
		majorPart = majorPart[:idx]
	}
	major, err := strconv.Atoi(majorPart)
	if err != nil {
		return 0
	}
	return major
}

// buildEscalationsPayload evaluates the run's per-path escalations for the
// single-run read (E53.4 / #2227) and projects what fired onto the wire.
//
// Returns nil — the field is omitted — when the workflow declares no
// escalations (the short-circuit inside resolveEscalations, so ZERO extra
// reads on that path), when nothing fired, or when the evaluation failed
// (warn-logged, best-effort: this is the legibility surface, and the two GATES
// consuming the same resolver are where the fail-closed refusal lives).
//
// stageID is deliberately the run's currently gated stage where one exists, so
// the audit de-duplication this read shares with the gates keys on the same
// slot rather than minting a second entry per page-refresh.
func (s *Server) buildEscalationsPayload(ctx context.Context, runRow *run.Run) *runEscalationsPayload {
	wf, err := s.escalationsForRun(runRow)
	if err != nil || wf == nil {
		return nil
	}
	var stageID uuid.UUID
	if s.cfg.RunRepo != nil {
		if stages, serr := s.cfg.RunRepo.ListStagesForRun(ctx, runRow.ID); serr == nil {
			for _, st := range stages {
				if st.State == run.StageStateAwaitingApproval {
					stageID = st.ID
					break
				}
			}
		}
	}
	res, err := s.resolveEscalations(ctx, runRow, wf, stageID)
	if err != nil {
		s.cfg.Logger.Warn("escalations: evaluate failed; omitting escalations block",
			"run_id", runRow.ID.String(), "error", err.Error())
		return nil
	}
	if !res.Any() {
		return nil
	}
	out := &runEscalationsPayload{
		Summary: escalation.RenderFired(res),
		Fired:   make([]runEscalationFiredPayload, 0, len(res.Fired)),
		Require: runEscalationRequirePayload{
			Count:         res.Requirements.Count,
			MemberOf:      res.Requirements.MemberOf,
			MinPermission: res.Requirements.MinPermission,
			MaxAutonomy:   string(res.Requirements.MaxAutonomy),
		},
	}
	for _, f := range res.Fired {
		e := runEscalationFiredPayload{
			Index:       f.Index,
			Paths:       f.Escalation.Match.Paths,
			Labels:      f.Escalation.Match.Labels,
			ChangeKinds: f.Escalation.Match.ChangeKinds,
		}
		for _, t := range f.Escalation.Match.Triggers {
			e.Triggers = append(e.Triggers, string(t))
		}
		out.Fired = append(out.Fired, e)
	}
	return out
}

// delegationPayloadFrom projects an evaluated delegation.Result onto the
// wire payload, gating the workflow-v2 autonomy surface (autonomy, matrix,
// and each action's mode/source) on major >= 2.
//
// That gate is the point: delegation.Result carries a resolved matrix for a
// v0/v1 run driven by a campaign-level operator_agent override too (the
// override is projected onto one), and serializing it would change a v0/v1
// response the moment a campaign drove the run. A campaign override is a
// delegation INPUT, not a grammar version — so below major 2 the response
// stays byte-identical to today, override or not.
func delegationPayloadFrom(res *delegation.Result, major int) *runDelegationPayload {
	if res == nil {
		return nil
	}
	v2 := major >= 2
	out := &runDelegationPayload{
		Actions:             make([]runDelegationActionPayload, 0, len(res.Actions)),
		MustPageHuman:       res.MustPageHuman,
		ReviewerRejectClass: res.ReviewerRejectClass,
	}
	if res.ModelPolicy != nil {
		mp := &runDelegationModelPolicyPayload{
			Strategy: string(res.ModelPolicy.Strategy),
			Allowed:  res.ModelPolicy.Allowed,
		}
		if res.ModelPolicy.Defaults != nil {
			mp.Defaults = &runDelegationModelDefaultsPayload{
				Plan:      res.ModelPolicy.Defaults.Plan,
				Implement: res.ModelPolicy.Defaults.Implement,
				Review:    res.ModelPolicy.Defaults.Review,
			}
		}
		out.ModelPolicy = mp
	}
	for _, d := range res.Actions {
		a := runDelegationActionPayload{
			Action:      d.Action,
			Condition:   string(d.Condition),
			Met:         d.Met,
			UnmetReason: d.UnmetReason,
		}
		if v2 {
			a.Mode = string(d.Mode)
			a.Source = string(d.Source)
		}
		out.Actions = append(out.Actions, a)
	}
	if !v2 {
		return out
	}
	out.Autonomy = string(res.Tier)
	for _, m := range res.Matrix {
		out.Matrix = append(out.Matrix, runDelegationMatrixPayload{
			Action:      m.Action,
			Mode:        string(m.Mode),
			Condition:   string(m.Condition),
			MinSeverity: m.MinSeverity,
			Source:      string(m.Source),
		})
	}
	return out
}

// applyDriveSurfaces distills run_auto_advanced audit entries into the
// single-run read's drive fields (#1023): the full auto_advanced
// transition list (oldest first), the most recent entry's next_action,
// and the derived awaiting_merge presentation status. next_action and
// derived_status are suppressed on terminal runs — once the run
// completes, the recorded next step is history, not an instruction.
// awaiting_merge additionally requires an open PR on the row, mirroring
// the {gates resolved, checks green, PR open} derivation the
// checks_green_awaiting_merge stamp encodes at emission time. Corrupt
// payloads are skipped: the surface degrades to the readable entries.
//
// stages carries the run's stage rows (best-effort — nil on a read error,
// which fails OPEN to today's surface): a next_action naming a host dispatch
// (run_plan_stage / run_implement_stage) is SUPPRESSED once the named stage has
// advanced past the host-spawnable states {pending, awaiting_host_dispatch}, so
// a parked run_implement_stage entry no longer lags a stage behind after
// implement dispatches/succeeds (#1961). derived_status distillation is
// unchanged.
//
// dispatcherQueued marks the host-spawnable stages the host dispatcher has
// queued for a local concurrency slot with a live waiter
// (hostDispatcherQueuedStages, #5267); a dispatch action naming such a stage is
// SUPPRESSED too, because the dispatcher already owns that dispatch and a
// second one from the operator host would double-drive the stage. nil (an
// unmarked run, or any read degrade) suppresses nothing.
func applyDriveSurfaces(resp *runResponse, runRow *run.Run, entries []*audit.Entry, stages []*run.Stage, dispatcherQueued map[uuid.UUID]bool) {
	if len(entries) == 0 {
		return
	}
	// Defensive sort; the postgres repository already returns the
	// per-run chain sequence-ascending. Stable so fakes that surface
	// unsequenced entries keep their append order.
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].Sequence < entries[j].Sequence
	})
	var latest *drive.Advance
	for _, e := range entries {
		var adv drive.Advance
		if json.Unmarshal(e.Payload, &adv) != nil {
			continue
		}
		resp.AutoAdvanced = append(resp.AutoAdvanced, runAutoAdvancePayload{
			Rule:      string(adv.Rule),
			From:      adv.From,
			To:        adv.To,
			Parked:    adv.Parked,
			Timestamp: e.Timestamp,
		})
		latest = &adv
	}
	if latest == nil || runRow.State.IsTerminal() {
		return
	}
	if latest.NextAction != nil && !nextActionStale(latest.NextAction.Action, stages, dispatcherQueued) {
		resp.NextAction = &runNextActionPayload{
			Action: latest.NextAction.Action,
			Detail: latest.NextAction.Detail,
			PRURL:  latest.NextAction.PRURL,
		}
	}
	if latest.Rule == drive.RuleChecksGreenAwaitingMerge && runRow.PullRequestURL != nil {
		resp.DerivedStatus = "awaiting_merge"
	}
	// Negative mirror (#1045): the latest stamp is ci_failed and the PR
	// is open → the derived ci_failed presentation status. Keying off the
	// LATEST entry means a later checks_green/fixup_rereview_repark stamp
	// naturally supersedes it (and vice versa) with no separate
	// supersession code.
	if latest.Rule == drive.RuleCIFailed && runRow.PullRequestURL != nil {
		resp.DerivedStatus = "ci_failed"
	}
	// Detection-only cancellation park (#4706): the latest stamp is
	// ci_cancelled — a required check concluded cancelled/stale at the
	// run's CURRENT recorded head — and the PR is open → the derived
	// ci_cancelled presentation status. Same guard as ci_failed: a later
	// ci_recovered / checks_green stamp supersedes it with no separate
	// supersession code.
	if latest.Rule == drive.RuleCICancelled && runRow.PullRequestURL != nil {
		resp.DerivedStatus = "ci_cancelled"
	}
	// Acceptance-gate presentation statuses (E31.17 / #1568): when the latest
	// stamp is an acceptance-gate rule and the PR is open, the derived status
	// is the rule name itself — acceptance_pending / acceptance_settled_outcome_unknown
	// / acceptance_triage / acceptance_verdict_unshipped (E72.11 / #3447), and
	// the decomposed-parent review-coverage hold review_coverage_incomplete
	// (#4219).
	// next_action already carried through generically above (await_acceptance /
	// read_acceptance_audit / read_acceptance_triage).
	// Keying off the LATEST entry means a later checks_green_awaiting_merge
	// stamp (acceptance passed) supersedes these to awaiting_merge.
	if runRow.PullRequestURL != nil {
		switch latest.Rule {
		case drive.RuleAcceptancePending,
			drive.RuleAcceptanceOutcomeUnknown,
			drive.RuleAcceptanceTriage,
			drive.RuleAcceptanceVerdictUnshipped,
			drive.RuleReviewCoverageIncomplete:
			resp.DerivedStatus = string(latest.Rule)
		}
	}
}

// nextActionStale reports whether a distilled next_action naming a host
// dispatch has been outrun by the named stage's actual state (#1961). The
// recorded next_action lags because applyDriveSurfaces surfaces the LATEST
// run_auto_advanced entry unconditionally — a parked run_implement_stage entry
// survives after implement dispatches/succeeds since nothing re-stamps until
// reviews settle, so the surface keeps naming a dispatch the operator already
// performed. It maps the two host-dispatch park actions to their stage type and
// SUPPRESSES (returns true) when the named stage exists and its state is outside
// the host-spawnable set {pending, awaiting_host_dispatch} — i.e.
// dispatched/running/terminal. Every other action (await_acceptance, merge_pr,
// classify_ci_failure, fishhawk_approve_deploy, read_acceptance_*) is never
// suppressed; a retried stage re-opened to pending naturally re-surfaces the
// action.
//
// A still-host-spawnable stage is SUPPRESSED as well when dispatcherQueued
// marks it (#5267): on an auto_dispatch run the host dispatcher has queued
// that stage for a local concurrency slot and a live waiter is re-posting it,
// so the dispatch the action names is already in hand. The map is consulted
// ONLY for a stage in {pending, awaiting_host_dispatch}; a stage at any later
// state is decided by the #1961 branch alone. An unmarked stage (nil map, no
// live waiter, a holding slot) surfaces the action as before.
//
// The NO-MATCHING-ROW fall-through splits on whether the stage list carries any
// evidence at all (#3014), and the two branches point OPPOSITE ways on purpose:
//
//   - A NON-EMPTY list with no stage of the named type is positive evidence
//     that this workflow DECLARES no such stage — the backlog_grooming shape,
//     whose run rows are materialized one-per-declared-spec-stage at
//     run-create. Naming a host dispatch of a stage the run will never have is
//     never actionable, so it is SUPPRESSED. This is what makes the two
//     grooming runs already carrying a historical run_implement_stage stamp
//     (1499bdb0, 7bd6c6d3) read correctly — the emission-side fix cannot
//     retroactively repair an entry already written.
//   - A NIL or EMPTY list is NOT evidence about the workflow's shape: it is the
//     caller's documented read-error degrade (applyDriveSurfaces and
//     stageNextAction both pass nil when ListStagesForRun errors). It keeps
//     failing OPEN toward surfacing, so a degraded read never silently hides a
//     dispatch the operator genuinely owes.
func nextActionStale(action string, stages []*run.Stage, dispatcherQueued map[uuid.UUID]bool) bool {
	var wantType run.StageType
	switch action {
	case "run_plan_stage":
		wantType = run.StageTypePlan
	case "run_implement_stage":
		wantType = run.StageTypeImplement
	default:
		return false // not a host-dispatch park action → never stale
	}
	for _, st := range stages {
		if st == nil || st.Type != wantType {
			continue
		}
		switch st.State {
		case run.StageStatePending, run.StageStateAwaitingHostDispatch:
			// Still host-spawnable: the dispatch is genuinely next unless the
			// host dispatcher already holds it in a live slot queue (#5267).
			return dispatcherQueued[st.ID]
		default:
			return true // advanced past the spawnable states → the recorded action is stale
		}
	}
	if len(stages) == 0 {
		return false // no evidence (read-error degrade) → fail toward surfacing
	}
	return true // the run declares no stage of this type → the action names a stage that will never exist
}

// hostDispatcherQueuedStages marks the run's host-spawnable plan and
// implement stages that the host dispatcher has QUEUED for a local
// concurrency slot with a live waiter (#5267). Those are the stages a
// run_plan_stage / run_implement_stage next_action would invite the operator
// to dispatch a second time: the dispatcher re-posts a queued stage every tick
// (inside the queue TTL), so waiter_live stays true while it runs and goes
// false within one TTL after it stops, which re-surfaces the action.
//
// Every degrade fails OPEN (returns nil or leaves the stage unmarked, so the
// action surfaces): a run without the auto_dispatch mark, a nil stage list, no
// stage in {pending, awaiting_host_dispatch}, a nil or erroring concurrency
// store (stageConcurrencyBlocks' own best-effort posture), a stage with no
// slot row, a queued row whose waiter is not live, and a holding row.
func (s *Server) hostDispatcherQueuedStages(ctx context.Context, runRow *run.Run, stages []*run.Stage) map[uuid.UUID]bool {
	if runRow == nil || !runRow.AutoDispatch {
		return nil
	}
	var ids []uuid.UUID
	for _, st := range stages {
		if st == nil || (st.Type != run.StageTypePlan && st.Type != run.StageTypeImplement) {
			continue
		}
		switch st.State {
		case run.StageStatePending, run.StageStateAwaitingHostDispatch:
			ids = append(ids, st.ID)
		}
	}
	blocks := s.stageConcurrencyBlocks(ctx, ids)
	var out map[uuid.UUID]bool
	for _, id := range ids {
		b := blocks[id]
		if b == nil || b.Status != stageConcurrencyStatusQueued || !b.WaiterLive {
			continue
		}
		if out == nil {
			out = make(map[uuid.UUID]bool, len(ids))
		}
		out[id] = true
	}
	return out
}

const (
	// concernShortSummaryMaxBytes bounds each concern item's note-derived
	// short_summary label to 100 bytes total (marker included), preserving
	// the #1727/#1749 bounded-payload invariant while giving one default
	// get_run_status call a recognisable per-concern label (#2488).
	concernShortSummaryMaxBytes = 100
	// concernShortSummaryMarker is appended when the collapsed note is cut.
	concernShortSummaryMarker = "..."
)

// concernShortSummary derives the bounded one-line recognition label from a
// reviewer note. It is pure string manipulation — no model inference on this
// read path. Contract, in order:
//
//   - Whitespace is ALWAYS collapsed: strings.Fields splits on every run of
//     whitespace (newlines, tabs, carriage returns, repeated spaces) and the
//     join with a single space + implicit trim yields exactly one line for
//     every note, short or long alike.
//   - "Non-empty" here means NON-BLANK AFTER WHITESPACE COLLAPSING: a note
//     that is empty or whitespace-only collapses to "" and returns "", so the
//     omitempty json tag drops the key — there is nothing to derive and
//     nothing is fabricated.
//   - A note that already fits the bound IS its own label; returning the whole
//     collapsed note is intended behaviour, not a leak.
//   - A longer note is cut to concernShortSummaryMaxBytes-len(marker) bytes and
//     the marker is appended, so the result is at most 100 bytes in total.
func concernShortSummary(note string) string {
	collapsed := strings.Join(strings.Fields(note), " ")
	if collapsed == "" {
		return ""
	}
	if len(collapsed) <= concernShortSummaryMaxBytes {
		return collapsed
	}
	// Budget: 100 - len("...") = 97 bytes of note text + a 3-byte ASCII marker
	// = at most 100 bytes. The UTF-8 backtrack below only ever REMOVES bytes,
	// so the 100-byte ceiling holds strictly.
	cut := concernShortSummaryMaxBytes - len(concernShortSummaryMarker)
	// Backtrack off any UTF-8 continuation byte (b&0xC0 == 0x80) so the cut
	// never lands mid-rune and never emits U+FFFD; the cut > 0 guard stops a
	// pathological all-continuation prefix walking below index 0.
	for cut > 0 && collapsed[cut]&0xC0 == 0x80 {
		cut--
	}
	return collapsed[:cut] + concernShortSummaryMarker
}

// buildRunConcernsPayload is the unadorned ledger projection.
func buildRunConcernsPayload(all []*concern.Concern, claimed map[uuid.UUID]struct{}) *runConcernsPayload {
	return fixupAdvisory{}.buildRunConcernsPayload(all, claimed)
}

// buildRunConcernsPayload renders the concern summary for the
// single-run read from a SUCCESSFUL store read (#964, #3043). It is called
// only on the success path (handleGetRun leaves the field nil on the
// unwired / read-error paths), so it returns a POPULATED payload even
// for an empty open set (open:0, by_state:{}, items:[]) — making PRESENCE
// authoritative: present == the store was read; absent == it was not. Items
// stays a non-nil slice so the JSON renders `[]`, not `null`. OpenImplement
// is computed here over the FULL open set — the authoritative implement-stage
// count the MCP hint transports rather than re-deriving from a bounded Items.
//
// It receives ALL of the run's concern rows since E45.83 / #3618, not just the
// open ones, and derives the open set itself with concern.State.IsOpen() — the
// predicate ListOpenReviewConcernsByRun's WHERE clause duplicates, over the
// same ORDER BY, so Open/OpenImplement/Items are membership- and
// order-identical to the pre-#3618 ListOpenByRun-fed payload. The same single
// pass counts SupersededImplement, the retry-discarded implement-stage rows
// the open set cannot express.
func (a fixupAdvisory) buildRunConcernsPayload(all []*concern.Concern, claimed map[uuid.UUID]struct{}) *runConcernsPayload {
	out := &runConcernsPayload{
		ByState: make(map[string]int, 3),
		Items:   make([]runConcernPayload, 0, len(all)),
	}
	for _, c := range all {
		if !c.State.IsOpen() {
			// Settled. Only the retry-discarded implement-stage rows are counted;
			// every other settled state (addressed / waived / deferred /
			// addressed_by_condition, and a superseded PLAN concern, which no
			// implement fix-up can route) contributes nothing to this payload.
			if c.State == concern.StateSuperseded && c.StageKind == concern.StageKindImplement {
				out.SupersededImplement++
			}
			continue
		}
		out.Open++
		display := a.openState(c)
		out.ByState[display.State]++
		if c.StageKind == concern.StageKindImplement {
			out.OpenImplement++
		}
		out.Items = append(out.Items, runConcernPayload{
			ID:                c.ID,
			StageKind:         c.StageKind,
			Severity:          c.Severity,
			Category:          c.Category,
			openConcernState:  display,
			HasSuggestedPatch: c.SuggestedPatch != "",
			// DisplayNote, not the raw field (#2555): concernShortSummary
			// collapses a blank note to "" and the key is omitted, so a legacy
			// blank-note row appeared on the run-status surface with no label at
			// all. Feeding it the stand-in yields a bounded pointer label
			// instead; the collapse/bound/marker logic is unchanged.
			ShortSummary: concernShortSummary(c.DisplayNote()),
			// Persona ingest markers (E55.10 / #3755).
			ReviewerRole:    c.ReviewerRole,
			QuoteUnverified: c.QuoteUnverified,
		})
		// Nil-safe: a nil claimed map yields ok==false for every lookup, so a run
		// whose claims could not be loaded (or that has none) simply carries no
		// markers.
		if _, ok := claimed[c.ID]; ok {
			out.Items[len(out.Items)-1].ClaimedByApproval = true
		}
	}
	return out
}

const (
	runsDefaultLimit = 50
	runsMaxLimit     = 200
)

// handleListRuns implements GET /v0/runs. Cursor-paginated by
// created_at DESC; filter params (repo, workflow_id, state) are
// additive — multiple filters AND together. Cursor encoding is
// shared with the audit endpoint via pageOffset / encodeOffsetCursor.
func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	if s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "run_repo_unconfigured",
			"runs endpoint requires a configured run repository", nil)
		return
	}
	q := r.URL.Query()
	limit, err := parseLimit(q.Get("limit"), runsDefaultLimit, runsMaxLimit)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			err.Error(), map[string]any{"field": "limit"})
		return
	}
	offset, err := decodeOffsetCursor(q.Get("cursor"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "cursor_invalid",
			err.Error(), nil)
		return
	}
	// include=merge_candidate_pass (#5683): opt-in, repeated or
	// comma-separated. An unrecognised value is a 400 (it was ignored before
	// #5683); the block names a pass awaiting a runner, so an anonymous
	// caller is refused 401 and a run-bound one 403.
	wantPass, badInclude := headOfLineWireParseInclude(q["include"])
	if badInclude != "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"include must be merge_candidate_pass",
			map[string]any{"field": "include", "got": badInclude, "allowed": []string{headOfLineWireIncludePass}})
		return
	}
	if wantPass {
		id := IdentityFrom(r.Context())
		if id.IsAnonymous() {
			s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
				"include=merge_candidate_pass requires an authenticated caller", nil)
			return
		}
		if isRunBoundSubject(id.Subject) {
			s.writeError(w, r, http.StatusForbidden, "run_token_forbidden",
				"a run-bound agent token may not read include=merge_candidate_pass; it names other runs' passes", nil)
			return
		}
	}
	stateFilter := q.Get("state")
	if stateFilter != "" {
		if _, ok := validRunStates[stateFilter]; !ok {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"state must be one of pending, running, succeeded, failed, cancelled",
				map[string]any{"field": "state", "got": stateFilter})
			return
		}
	}

	// pull_request_url and trigger_ref are optional equality
	// filters introduced in #216 for the threaded-runs view.
	// Empty value = no constraint (matches the SQL convention);
	// any non-empty value is passed verbatim.
	var prURLFilter *string
	if v := q.Get("pull_request_url"); v != "" {
		prURLFilter = &v
	}
	var triggerRefFilter *string
	if v := q.Get("trigger_ref"); v != "" {
		triggerRefFilter = &v
	}
	// runner_kind is the ADR-022 / #388 filter — compliance
	// consumers project to `github_actions` only to reproduce the
	// pre-pluggable-backends view. Validated against the closed
	// set so bad values surface as a clean 400 (not a silent
	// no-results page).
	var runnerKindFilter *string
	if v := q.Get("runner_kind"); v != "" {
		if _, ok := run.ValidRunnerKinds[v]; !ok {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				validRunnerKindsMessage,
				map[string]any{"field": "runner_kind", "got": v})
			return
		}
		runnerKindFilter = &v
	}

	// Account-scoped listing (ADR-057 / E44.5): bound the page to the
	// caller's tenant account. An empty caller account (bearer/operator token
	// with no account, or anonymous) is no constraint — the pre-tenancy view.
	// A tenanted caller sees its own runs plus untenanted (NULL account_id)
	// rows, per ListRunsFilter.AccountID's contract.
	accountFilter := IdentityFrom(r.Context()).AccountID

	// Fetch one extra row so we can tell whether there's a next
	// page without a separate COUNT query. The trick: ask for
	// limit+1, drop the extra in the response if present.
	rows, err := s.cfg.RunRepo.ListRuns(r.Context(), run.ListRunsFilter{
		Repo:           q.Get("repo"),
		WorkflowID:     q.Get("workflow_id"),
		State:          stateFilter,
		PullRequestURL: prURLFilter,
		TriggerRef:     triggerRefFilter,
		RunnerKind:     runnerKindFilter,
		AccountID:      accountFilter,
		Limit:          limit + 1,
		Offset:         offset,
	})
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"list runs failed", map[string]any{"error": err.Error()})
		return
	}

	var nextCursor string
	if len(rows) > limit {
		nextCursor = encodeOffsetCursor(offset + limit)
		rows = rows[:limit]
	}

	// Repo-scoped narrowing (ADR-057 Amendment A2 / #2071), applied AFTER the
	// account filter and strictly on top of it: drop page rows whose repo the
	// caller holds no forge `read` on. Nil filter (no mirror wired, bearer /
	// anonymous caller, or a workspace admin) allows every row.
	//
	// The cursor is deliberately computed BEFORE filtering, from the
	// pre-filter row count: the offset cursor counts rows the QUERY returned,
	// so a filtered page can come back shorter than `limit` while next_cursor
	// stays non-empty. Following the cursor to exhaustion still yields every
	// visible row exactly once (runs_list_test.go pins that), which is the
	// property clients need; a page-fill loop would need an enumerable
	// allowed-repo set the mirror cannot supply.
	//
	// Lineage links (#6201) are projected PER ROW through ONE viewer per
	// request, seeded with the page rows; page membership (the account and
	// repo filters above) is unchanged. So a row the direct-GET predicate
	// rejects can still be listed (the list's own membership rule admits
	// it) while another row's link to it is redacted. Cost: one memoized
	// GetRun per distinct OFF-page ancestor, bounded by the page size; an
	// on-page ancestor costs no read.
	filter, ok := s.requestRepoFilter(w, r)
	if !ok {
		return
	}
	viewer := s.newRunLineageViewer(r.Context())
	viewer.seed(rows)
	items := make([]runResponse, 0, len(rows))
	for _, ru := range rows {
		allowed, ferr := filter.allows(r.Context(), ru.Repo)
		if ferr != nil {
			s.writeRepoFilterUnavailable(w, r)
			return
		}
		if !allowed {
			continue
		}
		items = append(items, viewer.response(ru))
	}
	if wantPass {
		s.headOfLineWirePassBlocks(r.Context(), items)
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"items":       items,
		"next_cursor": nextCursor,
	})
}

// validRunStates pins the closed set per docs/api/v0.openapi.yaml.
// Schema constraint mirrors backend/internal/postgres/migrations/0001
// CHECK; defense-in-depth at the handler keeps a typo from
// reaching the DB layer.
var validRunStates = map[string]struct{}{
	string(run.StatePending):   {},
	string(run.StateRunning):   {},
	string(run.StateSucceeded): {},
	string(run.StateFailed):    {},
	string(run.StateCancelled): {},
}

// handleCancelRun implements POST /v0/runs/{run_id}/cancel.
// Idempotent: cancelling an already-cancelled run returns 200 with
// the same body as a fresh cancel. Cancelling a terminally-completed
// run (succeeded / failed) returns 409 because the state machine
// rejects the transition.
func (s *Server) handleCancelRun(w http.ResponseWriter, r *http.Request) {
	if !s.requireWriteScope(w, r, "write:runs") {
		return
	}
	if s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "run_repo_unconfigured",
			"runs endpoint requires a configured run repository", nil)
		return
	}
	runID, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": r.PathValue("run_id")})
		return
	}

	got, err := s.cfg.RunRepo.TransitionRun(r.Context(), runID, run.StateCancelled)
	if err != nil {
		if errors.Is(err, run.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "run_not_found",
				"no run with that id", map[string]any{"run_id": runID.String()})
			return
		}
		var inv run.InvalidTransitionError
		if errors.As(err, &inv) {
			s.writeError(w, r, http.StatusConflict, "invalid_state_transition",
				err.Error(),
				map[string]any{"run_id": runID.String(), "from": inv.From, "to": inv.To})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"cancel run failed", map[string]any{"error": err.Error()})
		return
	}

	// #3389: a run carrying approved-but-unpersisted retire_scenario entries
	// whose acceptance stage never spawned drops them on cancel; record that
	// on the chain (best-effort, idempotent — the already-cancelled 200
	// re-enters here and appends nothing new). The 200 body is unchanged.
	s.recordAcceptanceRetirementsDroppedOnCancel(r.Context(), runID, cancelSourceOperator)
	// #4186: cancel the run's non-terminal decomposition children BEFORE the
	// 200, so a caller reading them after the response sees them cancelled.
	// The already-cancelled re-entry runs it too, converging a child a
	// transient error left behind. Best-effort; the body is unchanged.
	s.cascadeCancelToDecomposedChildren(r.Context(), runID, cancelSourceOperator)
	// ADR-092 (E83.85 / #4200): a cancelled run never holds a merge-candidate
	// line. Drop its active queue entry (run_cancelled) and, when it was live,
	// pump the base so the next held pass is admitted — BEFORE the 200, so a
	// caller reading the base after the response sees the hand-off. Detached
	// from the request's cancellation so a client disconnect cannot strand a
	// half-run admission. Best-effort and idempotent: the already-cancelled
	// re-entry finds no active entry and does nothing.
	s.releaseMergeCandidateQueueForRun(context.WithoutCancel(r.Context()), runID, mergeCandidateQueueReasonRunCancelled)

	s.writeJSON(w, r, http.StatusOK, s.runResponseForViewer(r.Context(), got))

	// E68.67 / #3562: delete the cancelled run's Fishhawk-owned branches.
	// AFTER the response, on a detached bounded goroutine, so the cancel
	// never waits on forge round-trips (#3562 approval condition 3). The
	// run_branches_swept row is still written by the goroutine.
	s.sweepRunBranchesDetached(r.Context(), got, sweepTriggerCancelled)
}

// postStatusCommentRequest is the JSON body for POST /v0/runs/{run_id}/status-comment.
type postStatusCommentRequest struct {
	GithubCommentID int64 `json:"github_comment_id"`
}

// handlePostStatusComment implements POST /v0/runs/{run_id}/status-comment.
// Records the CLI-posted GitHub comment id into a status_comment_posted audit
// entry using the same payload shape as the GHA sticky-comment path, so that
// findStatusCommentID in the Notifier picks up local-path entries naturally
// on subsequent GHA-side transitions (#428).
//
// Auth (#4483): write:runs, as rung 0 ahead of the configuration checks (the
// merge_observation.go precedent). An anonymous caller is 401 and a bearer
// without write:runs (a read-only token, a first-officer seat) is 403
// insufficient_scope; neither appends a status_comment_posted row. A run-bound
// mcp:run token gets no exemption: no in-run caller exists, and the only
// production caller is the operator CLI's sticky-comment helper, which sends
// its resolved bearer. Cookie sessions pass requireWriteScope as on every other
// write route.
func (s *Server) handlePostStatusComment(w http.ResponseWriter, r *http.Request) {
	if !s.requireWriteScope(w, r, "write:runs") {
		return
	}
	if s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "run_repo_unconfigured",
			"status-comment endpoint requires a configured run repository", nil)
		return
	}
	if s.cfg.AuditRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "audit_repo_unconfigured",
			"status-comment endpoint requires a configured audit repository", nil)
		return
	}
	runID, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": r.PathValue("run_id")})
		return
	}

	var req postStatusCommentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body is not valid JSON",
			map[string]any{"error": err.Error()})
		return
	}
	if req.GithubCommentID <= 0 {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"github_comment_id must be a positive integer",
			map[string]any{"field": "github_comment_id"})
		return
	}

	runRow, err := s.cfg.RunRepo.GetRun(r.Context(), runID)
	if err != nil {
		if errors.Is(err, run.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "run_not_found",
				"no run with that id", map[string]any{"run_id": runID.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get run failed", map[string]any{"error": err.Error()})
		return
	}

	var issueNumber int
	if runRow.IssueContext != nil {
		issueNumber = runRow.IssueContext.Number
	}
	payload, _ := json.Marshal(map[string]any{
		"kind":              string(issuecomment.KindStatusUpdate),
		"issue_number":      issueNumber,
		"repo":              runRow.Repo,
		"github_comment_id": req.GithubCommentID,
	})
	systemKind := audit.ActorSystem
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
		RunID:     runID,
		Timestamp: time.Now().UTC(),
		Category:  issuecomment.CategoryStatusCommentPosted,
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"audit append failed", map[string]any{"error": err.Error()})
		return
	}

	w.WriteHeader(http.StatusCreated)
}

// gatingReviewerProblem reports the COARSE deployment-capability problem
// that still HARD-FAILS run creation: NO reviewer backend is wired at all on
// this deployment (defaultPlanReviewer() == nil) while a gating plan stage
// (agent > 0, human == 0) needs one. This is a deployment-wide
// misconfiguration — there is zero review infrastructure — distinct from the
// finer-grained #1495 case of a SPECIFIC spec-declared reviewer's provider
// being unavailable while OTHER backends are wired (collected by
// unavailableSpecReviewers and degraded at the runtime review loop, not
// rejected). It is symmetric with the webhook dispatcher's coarse
// !PlanReviewerConfigured hard-fail (dispatcher.go), so both run-create paths
// hard-fail the no-backend case identically and irrespective of the
// per-reviewer optional flag. Empty string means a backend IS wired — any
// residual per-reviewer capability gap degrades rather than rejecting.
func (s *Server) gatingReviewerProblem(reviewers *spec.ReviewersConfig) string {
	if s.defaultPlanReviewer() != nil {
		return ""
	}
	if len(reviewers.Agents) > 0 {
		return "workflow declares agent-gated review (reviewers.agents, human == 0) but fishhawkd has no reviewer backend wired at all; set FISHHAWKD_ANTHROPIC_API_KEY, FISHHAWKD_ENABLE_LOCAL_CLAUDE_REVIEWER, or FISHHAWKD_ENABLE_CODEX_REVIEWER, or remove the reviewers.agents gate"
	}
	return "workflow declares agent-gated plan review (reviewers.agent > 0, human == 0) but fishhawkd has no PlanReviewer wired; set FISHHAWKD_ANTHROPIC_API_KEY or remove reviewers.agent"
}

// unavailableReviewer is one spec-declared reviewer whose provider cannot be
// resolved on this deployment (#1495) — a per-reviewer capability gap that
// degrades run creation rather than rejecting it.
type unavailableReviewer struct {
	provider string
	optional bool
	err      error
}

// unavailableSpecReviewers returns the agents-list reviewers whose provider
// cannot be resolved on this deployment (#1495), for the capability-gate
// graceful-degradation path. It is only meaningful once gatingReviewerProblem
// has returned "" (a reviewer backend IS wired): each entry is a per-reviewer
// capability gap that proceeds with a reviewer_capability_unavailable audit
// honoring its optional flag. The bare count form names no provider and
// resolves via the default adapter, so it yields no per-reviewer gaps here —
// its only failure mode is the coarse no-backend gate above.
func (s *Server) unavailableSpecReviewers(reviewers *spec.ReviewersConfig) []unavailableReviewer {
	if s.cfg.PlanReviewers == nil || len(reviewers.Agents) == 0 {
		return nil
	}
	var out []unavailableReviewer
	for _, a := range reviewers.Agents {
		if _, err := s.cfg.PlanReviewers.For(a.Provider, a.Model, a.ReasoningEffort); err != nil {
			out = append(out, unavailableReviewer{provider: a.Provider, optional: a.Optional, err: err})
		}
	}
	return out
}

// emitReviewerCapabilityUnavailable appends a global-chain
// reviewer_capability_unavailable audit entry at run-create time when a
// spec-declared reviewer's provider is unavailable on this deployment
// (#1495). No run row exists yet at the create gate, so it uses
// AppendGlobalChained (mirroring the run_rejected_misconfigured emission).
// The spec is authoritative for WHICH reviewers run and the FISHHAWKD_ENABLE_*
// flags are deployment capability gates, so this gap DEGRADES the run rather
// than rejecting it: the entry records the gap and the caller proceeds (the
// reviewer degrades again at the runtime review loop). The optional flag picks
// the log surface honoring the spec's policy — ERROR for optional:false (the
// deployment SHOULD have run it), INFO for optional:true (a quiet graceful
// skip). Best-effort: a nil AuditRepo is a no-op, an append error WARN-logs.
func (s *Server) emitReviewerCapabilityUnavailable(ctx context.Context, repo, workflowID, stage string, configuredAgents int, u unavailableReviewer) {
	knob := reviewerProviderEnvKnob(u.provider)
	if u.optional {
		s.cfg.Logger.Info("run-create: spec-declared optional reviewer unavailable on this deployment — proceeding (graceful skip)",
			"repo", repo, "workflow_id", workflowID, "stage", stage,
			"provider", u.provider, "enable_knob", knob, "error", u.err.Error())
	} else {
		s.cfg.Logger.Error("run-create: spec-declared reviewer unavailable on this deployment (optional:false) — proceeding; enable its capability to run it",
			"repo", repo, "workflow_id", workflowID, "stage", stage,
			"provider", u.provider, "enable_knob", knob, "error", u.err.Error())
	}
	if s.cfg.AuditRepo == nil {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"reason":            planreview.ReasonReviewerUnavailable,
		"provider":          u.provider,
		"optional":          u.optional,
		"stage":             stage,
		"workflow_id":       workflowID,
		"repo":              repo,
		"configured_agents": configuredAgents,
		// The resolution error verbatim (#3578): for a model rejection it carries
		// the did-you-mean + available set, so the audit ROW — not just the log —
		// records why the reviewer was unavailable (e.g. a bad deployment-default
		// reviewer model absent from a fresh snapshot).
		"error": u.err.Error(),
	})
	systemKind := audit.ActorKind("system")
	if _, aerr := s.cfg.AuditRepo.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(),
		Category:  "reviewer_capability_unavailable",
		ActorKind: &systemKind,
		Payload:   payload,
		AccountID: identityAccountID(ctx),
	}); aerr != nil {
		s.cfg.Logger.Warn("append reviewer_capability_unavailable audit entry failed",
			"repo", repo, "workflow_id", workflowID, "error", aerr.Error())
	}
}

// reviewerProviderEnvKnob names the deployment env knob whose capability gate
// enables a given reviewer provider, for the #1495 capability-framed audit and
// log messaging.
func reviewerProviderEnvKnob(provider string) string {
	switch provider {
	case "anthropic":
		return "FISHHAWKD_ANTHROPIC_API_KEY"
	case "claudecode":
		return "FISHHAWKD_ENABLE_LOCAL_CLAUDE_REVIEWER"
	case "codex":
		return "FISHHAWKD_ENABLE_CODEX_REVIEWER"
	case "antigravity":
		return "FISHHAWKD_ENABLE_ANTIGRAVITY_REVIEWER"
	default:
		return "FISHHAWKD_ANTHROPIC_API_KEY / FISHHAWKD_ENABLE_LOCAL_CLAUDE_REVIEWER / FISHHAWKD_ENABLE_CODEX_REVIEWER / FISHHAWKD_ENABLE_ANTIGRAVITY_REVIEWER"
	}
}
