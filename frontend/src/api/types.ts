/*
 * TypeScript mirrors of the OpenAPI schemas in docs/api/v0.openapi.yaml.
 * The backend validates on ingest. For mixed inbox rows the browser also
 * checks the variant before rendering. Update these types with the API.
 */

export type RunState = 'pending' | 'running' | 'succeeded' | 'failed' | 'cancelled';
// 'on_demand' is the operator-initiated NON-DIFF trigger form (E54.22 / #2826):
// the producer for a workflow declaring
// `applies_to: {trigger: [scheduled, on_demand]}`. Display sites render
// `run.trigger_source` verbatim, so widening the union is the only change
// needed; a future switch over this type will fail typecheck until it handles
// the new member, which is the desired direction.
export type TriggerSource = 'github_issue' | 'cli' | 'ui' | 'on_demand';

export interface Run {
  id: string;
  repo: string;
  workflow_id: string;
  workflow_sha: string;
  trigger_source: TriggerSource;
  trigger_ref: string | null;
  state: RunState;
  /**
   * Set when the dispatcher saw a non-terminal run on the same
   * (repo, trigger_ref) at create time and threaded this run as
   * its follow-up (#216).
   */
  parent_run_id?: string | null;
  /** The run whose plan was split to make this one. */
  decomposed_from?: string | null;
  /**
   * Set when the implement stage produced a pull_request artifact
   * (#216). The threaded-runs view groups by this column to render
   * "every run on this PR."
   */
  pull_request_url?: string | null;
  /**
   * Position in the CI-failure auto-retry chain (#279 / E16). 0 for
   * the canonical first attempt; N for the Nth retry. Compared
   * against max_retries_snapshot to decide whether more retries
   * are available.
   */
  retry_attempt: number;
  /**
   * Workflow's on_ci_failure.max_retries cap snapshotted at
   * run-create time (#280 / E16). Defaults to 1 when the spec
   * has no on_ci_failure block. Renders alongside retry_attempt
   * as "Retry N/M" on the run-detail header.
   */
  max_retries_snapshot: number;
  /** The issue as it was when the work started. Absent for other triggers. */
  issue_context?: { title: string; body: string; url: string; number: number };
  cost_usd_total?: number;
  created_at: string;
  updated_at: string;
}

/** A step a person recognizes. One can cover several stages. */
export type WorkStep = 'plan' | 'build' | 'check' | 'merge' | 'deploy' | 'unknown';
export type WorkState =
  | 'not_started'
  | 'starting'
  | 'moving'
  | 'waiting'
  | 'needs_person'
  | 'quiet'
  | 'failed'
  | 'unknown';

/** One unfinished piece of work. Child runs are folded into their parent. */
export interface WorkItem {
  run_id: string;
  campaign_id?: string;
  repo: string;
  title: string;
  issue_ref?: string;
  step: WorkStep;
  steps_done: number;
  steps_total: number;
  state: WorkState;
  state_since?: string;
  last_report_at?: string;
  started_at: string;
}

export interface ShippedWork {
  run_id: string;
  repo: string;
  title: string;
  merged_at: string;
  pull_request_url?: string;
}

/** GET /v0/work. `total` is absent when the read was incomplete. */
export interface WorkList {
  items: WorkItem[];
  shipped: ShippedWork[];
  total?: number;
  truncated: boolean;
  degraded: { reason: string; run_id?: string; detail?: string }[];
  checked_at: string;
}

export type StageState =
  | 'pending'
  | 'dispatched'
  | 'running'
  | 'awaiting_approval'
  // Deploy-stage parked states, mirroring the Go constants in
  // backend/internal/run/run.go (StageStateAwaitingDeployApproval /
  // StageStateAwaitingDeployment). awaiting_deploy_approval is the
  // pre-execution gate (operator action pending); awaiting_deployment
  // is the in-flight post-approval state while the delegated external
  // pipeline runs. The OpenAPI Stage.state enum may not yet enumerate
  // these even though the backend emits them — the mirror tracks the
  // wire values the SPA actually renders.
  | 'awaiting_deploy_approval'
  | 'awaiting_deployment'
  | 'succeeded'
  | 'failed'
  // Merge-supersede terminal state, mirroring the Go constant
  // backend/internal/run.StageStateSuperseded (#3083): the merge of the
  // change this stage was gating made it UNREACHABLE. Distinct from
  // 'failed' (attempted, did not pass) and 'cancelled' (an operator halted
  // the run). Terminal, so the SPA renders it as a settled stage.
  | 'cancelled'
  | 'superseded';

// Deliberately NOT widened to 'acceptance' (#1715): the OpenAPI Stage.type
// enum is still [plan, implement, review, deploy] even though the backend runs
// `type: acceptance` stages (.fishhawk/workflows.yaml feature_change). The
// mirror tracks the documented wire enum, so a consumer that needs the
// acceptance stage (the run-narrative acceptance section) keys off the
// acceptance_outcome_recorded audit entry's stage_id rather than stage.type.
export type StageType = 'plan' | 'implement' | 'review' | 'deploy';
export type ExecutorKind = 'agent' | 'human';
export type FailureCategory = 'A' | 'B' | 'C' | 'D';

/**
 * Mirrors backend/internal/run.FailureCategory.Description(). Keep
 * the two in sync — the audit log and the UI must agree on wording.
 * Update both sides together; there is no schema-sync CI for the
 * Go-vs-TS string here, so drift is silent.
 */
export const FAILURE_DESCRIPTIONS: Record<FailureCategory, string> = {
  A: 'agent failure',
  B: 'constraint or policy violation',
  C: 'infrastructure failure',
  D: 'approval timeout or rejection',
};

export function describeFailure(cat: FailureCategory | null | undefined): string | null {
  if (!cat) return null;
  return FAILURE_DESCRIPTIONS[cat] ?? cat;
}

/**
 * The persisted shape of a stage's workflow-spec gate (#213). Mirrors
 * the StageGate schema in docs/api/v0.openapi.yaml. Approval gates
 * carry approvers; check gates don't. The pre-#254 `blocking_checks`
 * array was dropped in v0.2 (ADR-017 / #249) — required CI checks
 * now live in branch protection and surface via
 * GET /v0/stages/{id}/checks.
 */
export type StageGateType = 'approval' | 'check';

export interface StageGateApprovers {
  any_of?: string[];
  all_of?: string[];
}

export interface StageGate {
  type: StageGateType;
  approvers?: StageGateApprovers | null;
}

export interface Stage {
  id: string;
  run_id: string;
  sequence: number;
  type: StageType;
  executor: { kind: ExecutorKind; ref: string };
  state: StageState;
  started_at: string | null;
  ended_at: string | null;
  failure_category: FailureCategory | null;
  failure_reason: string | null;
  /**
   * Persisted workflow-spec gate. Omitted when the stage has no gate
   * (e.g. implement, or pre-#213 rows). The review-stage detail page
   * reads this to render the approval panel; live check state comes
   * from GET /v0/stages/{id}/checks.
   */
  gate?: StageGate;
  /**
   * The model the gate resolved for this stage's agent spawn, read
   * from the per-stage `model_resolved` audit (#1416). The wire always
   * carries it; it is empty string when no resolution was recorded for
   * the stage (the adapter-default spawn, and every stage of a run
   * approved before per-stage model selection landed). Optional here
   * only so existing Stage fixtures need not enumerate it — the UI
   * treats absent and empty identically (renders nothing).
   */
  resolved_model?: string;
  created_at: string;
  updated_at: string;
}

// Mirrors the OpenAPI Artifact.kind enum. 'acceptance' is the acceptance
// stage's verdict artifact (frontend/src/api/acceptance.ts), which the
// run-narrative acceptance section selects by kind (#1715).
export type ArtifactKind =
  | 'plan'
  | 'pull_request'
  | 'deployment'
  | 'acceptance'
  | 'release_notes'
  | 'grooming_report'
  | 'acceptance_transcript';

export interface Artifact<C = unknown> {
  id: string;
  stage_id: string;
  kind: ArtifactKind;
  schema_version: string | null;
  content_hash: string;
  content?: C;
  created_at: string;
}

export interface PaginatedList<T> {
  items: T[];
  next_cursor: string | null;
}

export type AuditActorKind = 'agent' | 'user' | 'system';

export interface AuditEntry {
  id: string;
  sequence: number;
  run_id: string;
  stage_id: string | null;
  ts: string;
  category: string;
  actor_kind: AuditActorKind | null;
  actor_subject: string | null;
  payload: unknown;
  prev_hash: string | null;
  entry_hash: string;
}

/*
 * Campaign surface (ADR-047 / #1437). Mirrors the Campaign / CampaignItem /
 * CampaignRollup / CampaignNextAction / CampaignStatus schemas in
 * docs/api/v0.openapi.yaml, which in turn match the JSON tags on
 * campaignResponse / campaignItemResponse / campaignRollupPayload /
 * campaignNextActionPayload in backend/internal/server/campaigns.go and
 * campaign.PauseReason in backend/internal/campaign/campaign.go verbatim.
 */
/**
 * Campaign lifecycle state.
 *
 * `awaiting_human` (E72.33 / #3660) is the DERIVED, NON-terminal state of a
 * campaign whose only remaining open items are human-led (`autonomy:low`): the
 * engine has no dispatchable work, but the campaign is neither finished nor
 * wedged, and it returns to `pending`/`running` once such an issue is relabelled
 * to a driveable tier.
 */
export type CampaignState =
  'pending' | 'running' | 'paused' | 'awaiting_human' | 'succeeded' | 'failed' | 'cancelled';

/**
 * `replanning` (#5379) is non-terminal: an approver rejected the item's plan
 * and it awaits the operator's restart verb; it is never a failure.
 */
export type CampaignItemState =
  | 'pending'
  | 'blocked'
  | 'running'
  | 'paused'
  | 'replanning'
  | 'succeeded'
  | 'failed'
  | 'cancelled';

export type PausePolicy = 'pause_campaign' | 'pause_item';

export type CampaignNextActionType = 'attention' | 'resume' | 'start_run' | 'wait' | 'complete';

/**
 * The campaign-level `operator_agent` delegation override (E25.12 / #1451).
 * When present it is the effective delegation contract for EVERY issue-run the
 * campaign drives — it wins WHOLESALE over each run's per-workflow
 * `operator_agent` (campaign > gate > workflow, never merged). Mirrors
 * spec.OperatorAgent / the OpenAPI Campaign.operator_agent object: each `may_*`
 * knob is the single condition under which the action is delegated;
 * `must_page_human` lists the events that always page; `model_policy` is the
 * scenario-A model-selection block, typed loosely to avoid coupling to the full
 * ModelPolicy schema. The OpenAPI shape is additionalProperties:true, so the
 * known knobs need not be exhaustive.
 */
export interface OperatorAgentOverride {
  may_approve?: string;
  may_route_fixup?: string;
  may_waive?: string;
  may_retry?: string;
  may_merge?: string;
  must_page_human?: string[];
  model_policy?: Record<string, unknown>;
}

export interface Campaign {
  id: string;
  repo: string;
  /** The epic the campaign decomposes, in `issue:N` form. */
  epic_ref: string;
  state: CampaignState;
  pause_policy: PausePolicy;
  /**
   * The campaign-level operator_agent delegation override (E25.12 / #1451).
   * Omitted when the campaign carries no override (each issue-run inherits its
   * per-workflow contract).
   */
  operator_agent?: OperatorAgentOverride;
  created_at: string;
  updated_at: string;
}

/**
 * Why a paused item was handed off to a human (E25.7). Present only while
 * the item is — or was — paused; every field is optional (omitempty on the
 * Go side).
 */
export interface PauseReason {
  /** The audit category that triggered the page (e.g. `campaign_gate_paged`). */
  page_event?: string;
  /** The run whose gate was handed off. */
  run_id?: string | null;
  /** The gate's stage, if any. */
  stage_id?: string | null;
  /** The gate/decision the human must own. */
  gate?: string;
}

export interface CampaignItem {
  id: string;
  issue_ref: string;
  /** Sibling issue refs this item depends on — the DAG edges (possibly empty). */
  depends_on: string[];
  /** The run executing this item. Omitted while the item is unlinked. */
  run_id?: string | null;
  state: CampaignItemState;
  /** Present only while the item is — or was — paused. */
  pause_reason?: PauseReason | null;
  created_at: string;
  updated_at: string;
  /**
   * What a running item waits on (E88.4 / #4528). Set only on the status
   * route, and only for a `running` item whose linked run is not terminal.
   */
  awaiting?: CampaignItemAwaiting | null;
}

/** The awaiting block's actor class. */
export type CampaignItemAwaitingKind = 'host_dispatcher' | 'human' | 'system';

/**
 * The deciding host dispatcher's state on a heartbeat-classified awaiting
 * block (#5489). Mirrors docs/api/v0.openapi.yaml's
 * `CampaignItemAwaitingHostDispatcher` schema and the json tags on
 * hostDispatcherObservation in
 * backend/internal/server/campaign_item_host_dispatcher.go key-for-key. Every
 * field but `state` is omitted when empty or zero. `refusal_detail` is the
 * dispatcher's own bounded text: render it as data, never as guidance.
 */
export interface CampaignItemAwaitingHostDispatcher {
  state:
    | 'live'
    | 'waiting'
    | 'in_flight'
    | 'held'
    | 'refusing'
    | 'capped'
    | 'paused'
    | 'stale'
    | 'absent';
  host?: string;
  last_heartbeat_at?: string;
  refusal_code?: string;
  refusal_detail?: string;
  refusal_first_at?: string;
  tick_failure_code?: string;
  daily_cap?: number;
  spawns_today?: number;
  cap_resets_at?: string;
  budget_source?: 'live_spec' | 'admission_spec' | 'admission_spec_fallback';
}

/**
 * Mirrors docs/api/v0.openapi.yaml's `CampaignItemAwaiting` schema and the
 * json tags on campaignItemAwaitingPayload in
 * backend/internal/server/campaign_item_awaiting.go. `reason` is typed as a
 * string so a reason added server-side still renders. `decision`,
 * `dispatch_hold` and `concurrency` (the stage's `StageConcurrency` slot
 * block, ADR-154 D3 / #5745) are typed loosely: this page renders none.
 */
export interface CampaignItemAwaiting {
  kind: CampaignItemAwaitingKind;
  reason: string;
  run_id: string;
  stage_id?: string;
  stage_type?: string;
  stage_state?: string;
  /** Server-constant guidance text for the reason. */
  next_step: string;
  decision?: Record<string, unknown>;
  decision_withheld?: boolean;
  decision_unavailable?: boolean;
  dispatch_hold?: Record<string, unknown>;
  host_dispatcher?: CampaignItemAwaitingHostDispatcher;
  concurrency?: Record<string, unknown>;
}

/**
 * The engine's readiness partition over a campaign's items. Every slice
 * holds issue refs; an item appears in exactly one slice. Each field is
 * always an array (never null).
 */
export interface CampaignRollup {
  eligible: string[];
  blocked: string[];
  running: string[];
  done: string[];
  failed: string[];
  cancelled: string[];
  paused: string[];
  /** Items whose plan an approver rejected (#5379); never folded into failed. */
  replanning: string[];
  /** Items only a person may do. */
  human_led?: string[];
}

export interface CampaignNextAction {
  action: CampaignNextActionType;
  /** The item the action refers to. Omitted for `wait` / `complete`. */
  issue_ref?: string;
  detail?: string;
}

/**
 * GET /v0/campaigns/{id}/status — the campaign + its items + the engine's
 * readiness rollup + the distilled next action, in one payload.
 */
export interface CampaignStatus {
  campaign: Campaign;
  items: CampaignItem[];
  rollup: CampaignRollup;
  next_action: CampaignNextAction;
}

/*
 * Attention queue (E40.1 / #1713). Mirrors the AttentionList /
 * AttentionItem / AttentionContext / AttentionDegraded schemas in
 * docs/api/v0.openapi.yaml (GET /v0/attention) field-for-field.
 */

/** The closed item-kind set, in priority order (1 = most urgent). */
export type AttentionItemKind =
  | 'plan_gate'
  | 'clarification'
  | 'scope_amendment'
  | 'scope_completeness'
  | 'deploy_approval'
  | 'acceptance_disposition'
  | 'split_verdict'
  | 'paged_concern'
  | 'review_gate'
  | 'attend_human_led_campaign'
  | 'captain_request'
  | 'crew_escalation';

export type AttentionDegradedReason =
  | 'concern_store_unconfigured'
  | 'scope_amendment_store_unconfigured'
  | 'campaign_store_unconfigured'
  | 'stage_read_failed'
  | 'acceptance_state_unreadable'
  | 'scope_amendment_read_failed'
  | 'concern_read_failed'
  | 'gate_view_history_incomplete'
  | 'gate_view_budget_exhausted'
  | 'plan_summary_unavailable'
  | 'clarification_unreadable'
  | 'scope_park_unreadable'
  | 'review_gate_undetermined'
  | 'plan_reviews_unreadable'
  | 'campaign_read_failed'
  | 'campaign_scan_truncated'
  | 'campaign_items_unreadable';

export interface AttentionReviewVerdict {
  reviewer_model?: string;
  /** The reviewer persona; absent for a standard reviewer, which can share its model. */
  persona?: string;
  verdict: string;
  concern_count: number;
}

export interface AttentionRequestedPath {
  path: string;
  operation: 'modify' | 'create';
}

/**
 * One failed acceptance criterion: its id and the request whose response the
 * failing assertion evaluated. The request fields are absent when the failed
 * criterion recorded no requests.
 */
export interface AttentionFailedCriterion {
  id: string;
  method?: string;
  path?: string;
  status?: number;
}

/**
 * One-screen decision context. Which fields are present depends on the
 * item kind — see the AttentionContext schema description.
 */
export interface AttentionContext {
  captain_request?: CaptainRequest;
  crew_escalation?: CaptainEscalationReference;
  // plan_gate
  plan_summary?: string;
  review_verdicts?: AttentionReviewVerdict[];
  // scope_amendment
  reason?: string;
  requested_paths?: AttentionRequestedPath[];
  // clarification
  questions?: { id: string; question: string; recommended_default?: string }[];
  // scope_completeness
  missing_paths?: string[];
  unsatisfied_assertions?: { type: string; path: string; literal: string }[];
  build_required_paths?: string[];
  // review_gate
  pull_request_url?: string;
  /**
   * Where the gate is answered: 'github' (approve the pull request) or
   * 'fishhawk' (POST /v0/stages/{id}/approvals). Always set on review_gate.
   */
  answered_on?: 'github' | 'fishhawk';
  // acceptance_disposition
  verdict?: string;
  criteria_failed?: number;
  criteria_skipped?: number;
  failed_criteria?: AttentionFailedCriterion[];
  // split_verdict / paged_concern (stage_kind: also deploy_approval, review_gate)
  stage_kind?: string;
  severity?: string;
  category?: string;
  reviewer_model?: string;
  note?: string;
  new_evidence?: string;
  dispute_reasons?: string[];
  confirmation_note?: string;
  /**
   * 'server_check' when a deterministic server check raised the concern
   * (absent for a reviewer-raised one). Only a Web UI session can clear such
   * a concern (ADR-143 D1); the card and decision panel mark it.
   */
  provenance?: 'server_check';
  /**
   * The PENDING agent waive proposal on a server-check paged_concern
   * (ADR-143 A1, #5229), present only while it is live at the run's recorded
   * head. Its reason, evidence and tradeoff text are agent-authored: render
   * them as text, never as markup.
   */
  waive_proposal?: AttentionWaiveProposal;
  // attend_human_led_campaign
  epic_ref?: string;
  human_led_refs?: string[];
  detail?: string;
}

/**
 * Mirrors backend waiveProposalView (server/waive_proposal.go): an operator
 * agent's pending waive proposal on a server-check concern (ADR-143 A1). The
 * proposal clears nothing; only a human on a Web UI session confirms or
 * rejects it. `check_key` (the flagged location and pattern class) is
 * server-written; `reason`, `evidence` and `tradeoff_cost` are not.
 */
export interface AttentionWaiveProposal {
  proposal_sequence: number;
  concern_id: string;
  stage_id?: string;
  proposed_by: string;
  proposed_by_actor_kind: string;
  proposed_at: string;
  judgement: string;
  tradeoff_cost?: string;
  reason: string;
  evidence: string;
  head_sha: string;
  check_key: string;
  category?: string;
  severity?: string;
  /** Always true: the reason, evidence and tradeoff text are agent-authored. */
  agent_authored: boolean;
}

export interface ScopeCompletenessDecision {
  decision: 'exempt' | 'amend' | 'fail';
  reason: string;
  /** Only with `amend`. */
  paths?: AttentionRequestedPath[];
}

export interface AttentionItem {
  /** Parked subject ID, captain_request:<ID> or crew_escalation:<sequence>. */
  id: string;
  kind: AttentionItemKind;
  priority: number;
  run_id?: string;
  campaign_id?: string;
  stage_id?: string;
  concern_id?: string;
  amendment_id?: string;
  repo: string;
  title: string;
  context: AttentionContext;
  /** SPA-relative link target: /runs/{id}, /runs/{id}/stages/{id} or /campaigns/{id}. */
  detail_path?: string;
  /** When the wait began. Absent when that was never recorded: say so, never show another time. */
  since?: string;
}

export interface AttentionDegraded {
  reason: AttentionDegradedReason;
  run_id?: string;
  campaign_id?: string;
  detail?: string;
}

/**
 * GET /v0/attention body. `truncated: true` or a non-empty `degraded`
 * means parked decisions may be missing. Inbox gaps are independent.
 */
export interface AttentionList {
  items: AttentionItem[];
  degraded: AttentionDegraded[];
  truncated: boolean;
  scanned_runs: number;
  captain_inbox?: CaptainInbox;
}

export interface CaptainInbox {
  unavailable: boolean;
  page_cut: boolean;
  escalations_truncated: boolean;
  closed_escalation_count?: number;
  escalation_completeness_notice?: string;
}

/*
 * Gate view (#1960). Mirrors the GateView / GateViewConcern /
 * GateViewSettledConcern / GateViewFixup / GateViewResolution /
 * GateViewDispute / GateViewSuppressedRelitigation schemas in
 * docs/api/v0.openapi.yaml (GET /v0/runs/{run_id}/gate-view). The
 * run-narrative verdicts section (#1715) joins reviewer verdicts to this
 * concern lifecycle ledger. The direct read also supplies review history
 * and optional checks. Missing checks do not establish success.
 */
export type GateViewStageKind = 'plan' | 'implement';

export interface GateViewFixup {
  sequence: number;
  reason?: string;
  outcome: 'pushed' | 'no_changes' | 'recovered' | 'superseded' | 'pending';
  apply_path?: string;
  head_sha?: string;
}

export interface GateViewResolution {
  sequence: number;
  round?: number;
  /** The reviewer verdict (`confirmed` / `reopened` / `superseded`). */
  resolution: string;
  note?: string;
}

export interface GateViewDispute {
  sequence: number;
  round?: number;
  veto_reason: string;
  resolution?: string;
  confirming_reviewer_model?: string;
  raising_reviewer_model?: string;
  note?: string;
}

/** One OPEN concern with its full decision context. */
export interface GateViewConcern {
  id: string;
  stage_kind: GateViewStageKind;
  round?: number;
  origin_review_sequence: number;
  reviewer_model?: string;
  severity_clamped_from?: string;
  quote_unverified?: boolean;
  severity: string;
  category: string;
  state: string;
  state_reason?: string;
  note: string;
  new_evidence?: string;
  settled_ref?: string;
  has_suggested_patch: boolean;
  fixups?: GateViewFixup[];
  resolutions?: GateViewResolution[];
  disputed?: boolean;
  disputes?: GateViewDispute[];
}

/**
 * One settled-ledger row. Unlike GateViewConcern it carries NO
 * origin_review_sequence, so a join against it cannot key on the raising
 * review's sequence.
 */
export interface GateViewSettledConcern {
  id: string;
  stage_kind: GateViewStageKind;
  state: string;
  severity_clamped_from?: string;
  quote_unverified?: boolean;
  severity: string;
  category: string;
  reviewer_model?: string;
  note: string;
  state_reason?: string;
  new_evidence?: string;
  settled_ref?: string;
}

export interface GateViewSuppressedRelitigation {
  settled_ref: string;
  settled_state: string;
  severity: string;
  category: string;
  note: string;
  reviewer_model?: string;
  origin_review_sequence: number;
}

export type GateReviewStatus = 'ok' | 'unavailable';

export interface GateReviewedHead {
  status: 'recorded' | 'head_unknown';
  unknown_reason?: string;
  kind?: string;
  origin?: string;
  sha?: string;
  tree_sha?: string;
  change_id?: string;
  base_sha?: string;
  diff_mode?: string;
  patch_rendered?: boolean;
  truncated?: boolean;
  inventory_best_effort?: boolean;
  changed_file_count?: number;
  full_file_count?: number;
  partial_files?: string[];
  omitted_files?: string[];
}

export interface GateReviewVerdict {
  sequence: number;
  stage_id?: string;
  review_round_sequence?: number;
  reviewer_kind?: string;
  reviewer_model?: string;
  persona?: string;
  authority?: string;
  verdict?: string;
  origin?: string;
  head_sha?: string;
  reason?:
    | 'missing_round_sequence'
    | 'round_not_found'
    | 'missing_stage'
    | 'stage_mismatch'
    | 'rounds_unavailable';
}

export interface GateReviewRound {
  sequence: number;
  stage_id?: string;
  round_origin?: string;
  rerun_of?: number;
  redispatch_of?: number;
  reviewed_head: GateReviewedHead;
  fixup_only: boolean;
  verdicts?: GateReviewVerdict[];
}

export interface GateReviewCommit {
  sha: string;
  kind: 'base_merge' | 'fixup' | 'pr_opened' | 'other';
  initial_publication: boolean;
  records: { category: string; sequence: number }[];
}

export interface GateReviewHistory {
  rounds_status: GateReviewStatus;
  verdicts_status: GateReviewStatus;
  commits_status: GateReviewStatus;
  children_status: GateReviewStatus;
  unavailable_sources: string[];
  rounds?: GateReviewRound[];
  unmatched_verdicts?: GateReviewVerdict[];
  post_review_commits?: GateReviewCommit[];
  has_children?: boolean;
}

export interface GateView {
  run_id: string;
  stage_kind?: GateViewStageKind;
  open: GateViewConcern[];
  settled: GateViewSettledConcern[];
  suppressed_relitigations: GateViewSuppressedRelitigation[];
  review_history?: GateReviewHistory | null;
  live_validation?: {
    pending_criteria_count: number;
    walk_ref?: string;
    filing_failed: boolean;
    filing_incomplete?: boolean;
  };
  gate_isolation?: {
    path: string;
    worst_class: string;
  };
  diff_secrets_suppressed?: { suppressed_hit_count: number };
  review_head_mismatch?: {
    stage_id: string;
    reviewed_tree_sha: string;
    pushed_tree_sha: string;
    review_round_sequence: number;
    reviewed_head_sha?: string;
    pushed_head_sha?: string;
  };
  review_diff_truncated?: {
    reason: string;
    changed_file_count: number;
    omitted_file_count: number;
    omitted_files?: string[];
    omitted_files_residual?: number;
    delta_re_review?: boolean;
    best_effort?: boolean;
  };
  history_incomplete: boolean;
  history_gaps?: string[];
}

/*
 * Repo dashboard rollups (E40.3 / #1714). Mirrors the RepoThroughput /
 * RepoHealth / RepoEconomics / RepoPosture schemas in
 * docs/api/v0.openapi.yaml, served by GET /v0/repos/{owner}/{name}/{...}
 * (backend/internal/server/repodash.go). The shared wire goldens
 * testdata/wire/repodash_*.json pin these shapes on both sides.
 */

/**
 * The window envelope every rollup carries. `truncated: true` means the
 * server's scan ceiling stopped the run scan before the look-back boundary
 * — the rollup is PARTIAL, and each panel says so.
 */
export interface RepoDashWindow {
  repo: string;
  window_start: string;
  window_end: string;
  window_weeks: number;
  runs_scanned: number;
  truncated: boolean;
}

/** One ISO week (UTC, Monday start) of merged changes, bucketed by merge time. */
export interface RepoWeekCount {
  week_start: string;
  merged_changes: number;
}

export interface RepoGateWaitRollup {
  gate: string;
  samples: number;
  median_wait_seconds: number;
}

/** Wait-on-human latency (#1702), folded over the runs that resolved a rollup. */
export interface RepoWaitOnHuman {
  runs: number;
  median_total_wait_seconds: number;
  total_wait_on_human_seconds: number;
  gates: RepoGateWaitRollup[];
}

/** GET /v0/repos/{owner}/{name}/throughput body. */
export interface RepoThroughput extends RepoDashWindow {
  weeks: RepoWeekCount[];
  merged_changes: number;
  /** created_at → earliest pr_merged, median over `cycle_time_samples` runs. */
  median_cycle_time_seconds: number;
  cycle_time_samples: number;
  /** Merged runs with no pr_merged row, left out of the median. */
  cycle_time_excluded: number;
  /** ABSENT (not a zero block) when no run in the window resolved a gate-latency rollup. */
  wait_on_human?: RepoWaitOnHuman;
}

export interface RepoFailureMix {
  A: number;
  B: number;
  C: number;
  D: number;
}

/** GET /v0/repos/{owner}/{name}/health body. Every rate is 0 on a zero denominator. */
export interface RepoHealth extends RepoDashWindow {
  runs_considered: number;
  plan_approval_samples: number;
  plan_first_shot_approvals: number;
  plan_first_shot_approval_rate: number;
  fixup_runs: number;
  fixup_rate: number;
  acceptance_samples: number;
  acceptance_passed: number;
  acceptance_not_validated: number;
  acceptance_failed: number;
  acceptance_undecidable: number;
  acceptance_pass_rate: number;
  failure_categories: RepoFailureMix;
}

export interface RepoWeekEconomics {
  week_start: string;
  cost_usd: number;
  cache_read_ratio: number;
  reuse_factor: number;
  net_savings_usd: number;
}

/** budget.Tier* in backend/internal/budget/budget.go. */
export type BudgetTier = 'ok' | 'warn' | 'over' | 'ack_required' | 'page';

/** One workflow's ADR-030 periodic-budget burn. */
export interface RepoBudgetBurn {
  workflow_id: string;
  period: 'weekly' | 'monthly';
  period_start: string;
  limit_usd: number;
  spent_usd: number;
  fraction: number;
  tier: BudgetTier;
  enforcement: 'advisory' | 'blocking';
}

export interface RepoEconomics extends RepoDashWindow {
  cost_entries: number;
  total_cost_usd: number;
  merged_changes: number;
  cost_per_merged_change_usd: number;
  weeks: RepoWeekEconomics[];
  /** Omitted when no workflow in the window declares a periodic budget. */
  budgets?: RepoBudgetBurn[];
}

/**
 * The no-cost_recorded economics body: `{}`, or `{"truncated":true}` when the
 * scan was cut short (presence-not-status-code, like /cost).
 */
export interface RepoEconomicsEmpty {
  truncated?: boolean;
}

/** GET /v0/repos/{owner}/{name}/economics body. */
export type RepoEconomicsResponse = RepoEconomics | RepoEconomicsEmpty;

export interface PostureGate {
  type: string;
  autonomy?: string;
  approvers_any_of?: string[];
  approvers_all_of?: string[];
}

export interface PostureReviewers {
  agents?: Array<{ provider: string; model?: string }>;
  human?: number;
}

export interface PostureStageBudget {
  max_tokens?: number;
  max_runtime_seconds?: number;
  limit_usd?: number;
}

export interface PostureStage {
  id: string;
  type: string;
  executor: string;
  model?: string;
  gates?: PostureGate[];
  reviewers?: PostureReviewers;
  budget?: PostureStageBudget;
}

export interface PosturePeriodicBudget {
  period: 'weekly' | 'monthly';
  limit_usd: number;
  enforcement?: 'advisory' | 'blocking';
  warn_at?: number;
}

export interface PostureWorkflow {
  id: string;
  autonomy?: string;
  stages: PostureStage[];
  budgets?: PosturePeriodicBudget[];
}

/**
 * Workflow posture projected from the repo's newest run's cached spec.
 * `schema_supported` / `spec_valid` + `spec_error` drive the drift warning.
 */
export interface RepoPosture {
  repo: string;
  run_id: string;
  workflow_id: string;
  workflow_sha: string;
  version: string;
  schema_major: number;
  schema_hash?: string;
  schema_supported: boolean;
  spec_valid: boolean;
  spec_error?: string;
  workflows: PostureWorkflow[];
}

/** GET /v0/repos/{owner}/{name}/posture body: `{}` when no run carries a cached spec. */
export type RepoPostureResponse = RepoPosture | Record<string, never>;

export type ApprovalDecision = 'approve' | 'reject';

export interface ApprovalRequest {
  decision: ApprovalDecision;
  comment?: string;
  /** The plan that was shown. The server refuses the answer if it was replaced. */
  plan_artifact_id?: string;
}

/**
 * The 200 body of POST /v0/stages/{id}/approvals: the stage, plus labels for a
 * repeat submission. On a repeat the earlier answer stands and this one was
 * not recorded. A stage still in `awaiting_approval` after a first submission
 * needs more approvals.
 */
export interface ApprovalResult extends Stage {
  duplicate_submission?: boolean;
  prior_decision?: ApprovalDecision;
  prior_submitted_at?: string;
}

/*
 * Human-decision write surfaces wired into the attention queue (E40.2 /
 * #1717). Each mirrors an existing OpenAPI request/response shape in
 * docs/api/v0.openapi.yaml — no new endpoint, no schema change. Field
 * names are copied field-for-field from the OpenAPI document.
 */

export type ScopeAmendmentDecision = 'approve' | 'deny';
export type ScopeAmendmentStatus = 'pending' | 'approved' | 'denied' | 'lapsed';

/** One requested path in a mid-stage scope amendment (#961). */
export interface ScopeAmendmentPath {
  path: string;
  operation: 'modify' | 'create';
}

/** Mirrors the ScopeAmendment schema — the decided-amendment response body. */
export interface ScopeAmendment {
  id: string;
  run_id: string;
  stage_id: string;
  paths: ScopeAmendmentPath[];
  reason: string;
  status: ScopeAmendmentStatus;
  decision_reason?: string;
  decided_by?: string;
  requested_at: string;
  decided_at?: string;
}

/** Body of POST /v0/runs/{run}/scope-amendments/{id}/decision. */
export interface ScopeAmendmentDecisionRequest {
  decision: ScopeAmendmentDecision;
  reason?: string;
}

/**
 * The updated concern row returned by the waive endpoint (#984). Deferred
 * concerns carry the identical row shape nested under
 * DeferredConcernResult.concern, so the alias below names the shared shape.
 */
export interface ConcernRow {
  id: string;
  run_id: string;
  stage_id: string;
  stage_kind: 'plan' | 'implement';
  severity: string;
  category: string;
  note: string;
  state: string;
  state_reason: string;
}
export type WaivedConcern = ConcernRow;

/**
 * The closed set of HUMAN concern judgements (ADR-117 D1 phase 2, E94.7 /
 * #4840) — the server's concern.HumanJudgements. `unlabelled` is the read of
 * an unjudged concern, never a judgement a human sends, so it is absent here.
 */
export type ConcernJudgement =
  | 'defect'
  | 'defect_pre_existing'
  | 'no_defect'
  | 'tradeoff'
  | 'preference'
  | 'stale'
  | 'insufficient_evidence';

/**
 * Body of POST /v0/concerns/{id}/waive — the REQUIRED audited reason and the
 * REQUIRED judgement (E94.7 / #4840). `tradeoff_cost` is required with a
 * `tradeoff` judgement and refused with any other. The server also accepts a
 * judgement-less waive whose reason opens with a recognised prefix
 * (`false_positive:`, `accepted_tradeoff:`, `preference:`); the panel always
 * sends an explicit judgement, so the type requires it.
 */
export interface ConcernWaiveRequest {
  reason: string;
  judgement: ConcernJudgement;
  tradeoff_cost?: string;
}

/**
 * Body of POST /v0/concerns/{id}/defer. `judgement` is REQUIRED (E94.7 /
 * #4840), with `tradeoff_cost` required for a `tradeoff` judgement and
 * refused otherwise. `parent_epic` is the only other operator-supplied field
 * the server cannot derive; the rest override server defaults.
 */
export interface ConcernDeferRequest {
  judgement: ConcernJudgement;
  tradeoff_cost?: string;
  parent_epic?: string;
  n?: string;
  type?: string;
  labels?: string[];
  note?: string;
}

/**
 * Body of POST /v0/concerns/{id}/waive-proposal/confirm (ADR-143 A1, #5229).
 * `proposal_sequence` names the live proposal. `reason` is the human's
 * OPTIONAL typed reason: when absent the server records a fixed template as
 * the concern's state_reason, never the agent's proposal text. The panel
 * never pre-fills it from the proposal.
 */
export interface ConfirmWaiveProposalRequest {
  proposal_sequence: number;
  reason?: string;
}

/** The confirm's 200 body: the waived concern row plus the acting-identity echo. */
export interface ConfirmedWaiveProposal extends ConcernRow {
  proposal_sequence: number;
  decided_by: string;
  credential_kind: string;
}

/**
 * Body of POST /v0/concerns/{id}/waive-proposal/reject. `reason` is
 * REQUIRED. A reject leaves the concern open.
 */
export interface RejectWaiveProposalRequest {
  proposal_sequence: number;
  reason: string;
}

/** The reject's 200 body. */
export interface RejectedWaiveProposal {
  concern_id: string;
  proposal_sequence: number;
  state: 'rejected';
  decided_by: string;
  credential_kind: string;
}

/** Mirrors DeferredConcernResult — the filed follow-up issue + deferred concern. */
export interface DeferredConcernResult {
  concern: ConcernRow;
  issue: {
    type: string;
    title: string;
    number: number;
    url: string;
    provider: string;
    applied_labels?: string[];
    defaulted_labels?: string[];
    missing_label_namespaces?: string[];
  };
}

/**
 * Body of POST /v0/runs/{run}/acceptance-arbitration. `reason` is required;
 * `acknowledge_failed_criteria` is required by the server (409
 * `acceptance_arbitration_requires_acknowledgement`) whenever the discharged
 * outcome carries `criteria_failed > 0`.
 */
export interface AcceptanceArbitrationRequest {
  reason: string;
  acknowledge_failed_criteria?: boolean;
}

/** The 200 body of the acceptance-arbitration endpoint. */
export interface AcceptanceArbitrationResult {
  run_id: string;
  acceptance_gate_state: string;
  outcome_sequence: number;
  arbitration_sequence: number;
  already_recorded: boolean;
}

export interface ApiError {
  error: string;
  message?: string;
  details?: Record<string, unknown>;
}

/*
 * Compliance export (Export v1) — TS mirrors of the wire structs in
 * backend/internal/server/audit_export.go, which themselves mirror
 * verifier/internal/audit/export.go field-for-field (ADR-054 / #1604).
 *
 * The body shape is BINDING: the external verifier's ParseExport
 * strict-decodes it with DisallowUnknownFields, so a field rename or
 * addition on EITHER side breaks the other. Change these in lockstep
 * with that Go file, never unilaterally. Continuation and partiality
 * ride the X-Fishhawk-Export-Complete / X-Fishhawk-Export-Next-Cursor
 * RESPONSE HEADERS, never the body — which is why `AuditExport` has
 * exactly three fields and no `complete` marker.
 */
export interface AuditExport {
  schema: string;
  exported_at: string;
  runs: Record<string, AuditExportRunData>;
}

/** Mirrors audit_export.go's exportRunData. `signing_key` carries omitempty. */
export interface AuditExportRunData {
  signing_key?: AuditExportSigningKey;
  audit_entries: AuditExportEntry[];
}

/** Mirrors audit_export.go's exportSigningKey. `public_key` is base64. */
export interface AuditExportSigningKey {
  public_key: string;
  issued_at: string;
  expires_at: string;
}

/**
 * Mirrors audit_export.go's exportEntry. The nullable fields carry NO
 * omitempty on the Go side, so they arrive as explicit JSON nulls —
 * exactly the values their hashes were computed over.
 */
export interface AuditExportEntry {
  id: string;
  sequence: number;
  run_id: string | null;
  stage_id: string | null;
  ts: string;
  category: string;
  actor_kind: string | null;
  actor_subject: string | null;
  payload: unknown;
  prev_hash: string | null;
  entry_hash: string;
}

/**
 * One question or task for the captain (ADR-159), as a signed-in person receives
 * it. Every text field was written by the asker: render it only as text.
 */
export interface CaptainRequest {
  /** "owner/name D1" */
  reference: string;
  repository: string;
  /** D1 for a decision, A1 for an action. Unique within the account. */
  id: string;
  kind: 'decision' | 'action';
  state: 'open' | 'answered' | 'done' | 'declined' | 'withdrawn' | 'dismissed' | 'retired';
  /** Open for longer than the server's limit. */
  stale: boolean;
  raised_by: string;
  raised_by_actor_kind: string;
  raised_at: string;
  question?: string;
  step?: string;
  options?: { key: string; label: string; recommended?: boolean }[];
  command?: string;
  detail?: string;
  blocks?: { kind: string; ref: string }[];
  /** A name the asker gave itself. It proves nothing. */
  seat_label?: { value: string; self_declared: boolean };
  retire_when?: { predicate: string; ref?: string; at?: string }[];
  topic?: string;
  supersedes?: string;
  open_blocks?: number;
  collapsed?: boolean;
  closed_at?: string;
  closed_by?: string;
  closed_by_actor_kind?: string;
  answer?: CaptainRequestReceipt & CaptainRequestAnswer;
  dismissal?: CaptainRequestReceipt & {
    route: string;
    reason: CaptainRequestCloseReason;
    note: string;
  };
  withdrawal?: CaptainRequestRef & { route: string; reason: string; note: string };
  retirement?: CaptainRequestRef & {
    predicate: string;
    superseded_by?: string;
    evidence: { sequence?: number; observed_state?: string; observed_at?: string };
  };
}

export interface CaptainRequestFlags {
  answered_by_raiser: boolean;
  non_session_credential: boolean;
  not_sitting_captain: boolean;
}

interface CaptainRequestRef {
  repository: string;
  kind: CaptainRequest['kind'];
  number: number;
}

interface CaptainRequestReceipt extends CaptainRequestRef {
  credential_kind: string;
  confirmed: boolean;
  flags: CaptainRequestFlags;
}

export interface CaptainEscalationReference {
  sent_sequence: number;
  sender_role: string;
  anchor:
    | { run_id: string; repository?: never; issue_ref?: never }
    | { repository: string; run_id?: never; issue_ref?: never }
    | { issue_ref: string; run_id?: never; repository?: never };
  age_seconds: number;
}

export interface CaptainRequestList {
  items: (CaptainRequest | CaptainEscalationReference)[];
  /** Older servers return only requests and pagination. */
  closed_escalation_count?: number;
  escalations_truncated?: boolean;
  escalation_completeness_notice?: string;
  next_cursor?: string;
}

/** An option key or `other` for a decision, `done` or `declined` for an action. */
export interface CaptainRequestAnswer {
  choice: string;
  text?: string;
  reason?: string;
}

export type CaptainRequestCloseReason =
  'moot' | 'duplicate' | 'answered_elsewhere' | 'misaddressed';
