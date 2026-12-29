import type { AuditEntry } from '@/api/types';
import { countWord } from '@/lib/words';

/*
 * Turns a record entry into a sentence. Each sentence may say only what the
 * entry's category and payload say (backend/internal/audit/categories.go), so
 * a payload that can't be read gives a shorter sentence, never a guess. A
 * category this client doesn't know gets a generic sentence and is never
 * dropped.
 *
 * Sentences hold fixed words, counts and short identifiers. Free text in a
 * payload may come from an agent: `entryReason` returns it for display as text,
 * and it never becomes part of a sentence.
 */

export interface EntrySentence {
  text: string;
  /** False when this client has no wording for the category. */
  known: boolean;
  /** The entry records something that failed or was refused by a check. */
  failed: boolean;
}

/** What the entry alone doesn't say, when the caller has read it. */
export interface SentenceContext {
  /** The type of the stage the entry belongs to, such as `plan`. */
  stageType?: string;
}

type Payload = Record<string, unknown>;
type Wording = string | { failed: string };
type Describe = (payload: Payload, context: SentenceContext) => Wording;

const STEP: Record<string, string> = {
  plan: 'the plan',
  implement: 'the build',
  review: 'the review',
  acceptance: 'the acceptance checks',
  deploy: 'the deployment',
};

function own<T>(table: Record<string, T>, key: unknown): T | undefined {
  return typeof key === 'string' && Object.hasOwn(table, key) ? table[key] : undefined;
}

export function payloadOf(entry: Pick<AuditEntry, 'payload'>): Payload {
  const p = entry.payload;
  return typeof p === 'object' && p !== null && !Array.isArray(p) ? (p as Payload) : {};
}

function count(value: unknown): number | null {
  return typeof value === 'number' && Number.isInteger(value) && value >= 0 ? value : null;
}

/** "two files"; null when the payload has no usable number. */
function counted(value: unknown, one: string, many = `${one}s`): string | null {
  const n = Array.isArray(value) ? value.length : count(value);
  return n === null ? null : `${countWord(n)} ${n === 1 ? one : many}`;
}

/** A short identifier. Anything that could be prose is left out. */
function token(value: unknown): string | null {
  return typeof value === 'string' && /^[\w.@/:#+-]{1,60}$/.test(value) ? value : null;
}

function pullRequest(p: Payload): string {
  const fromUrl =
    typeof p.pr_url === 'string'
      ? p.pr_url.match(/\/(?:pull|merge_requests)\/(\d+)/)?.[1]
      : undefined;
  const n = count(p.pr_number) || fromUrl;
  return n ? `pull request #${n}` : 'the pull request';
}

const cap = (s: string) => s[0].toUpperCase() + s.slice(1);

/** ADR-040: a delegated act names the rule that allowed it. */
const underLimits = (p: Payload) =>
  typeof p.delegated === 'string' && p.delegated !== '' ? ', as the agent limits allow' : '';

function approval(p: Payload, { stageType }: SentenceContext): Wording {
  const step = own(STEP, stageType) ?? 'a step that was waiting';
  if (p.decision === 'approve') return `Approved ${step}${underLimits(p)}`;
  if (p.decision === 'reject') return `Rejected ${step}${underLimits(p)}`;
  return `Answered ${step}, but the entry doesn't say how`;
}

function review(subject: string): Describe {
  return (p) => {
    const concerns =
      Array.isArray(p.concerns) && p.concerns.length > 0
        ? `, with ${counted(p.concerns, 'concern')}`
        : '';
    if (p.verdict === 'approve') return `Reviewed ${subject} and approved it${concerns}`;
    if (p.verdict === 'approve_with_concerns') {
      return `Reviewed ${subject} and approved it${concerns || ' with concerns'}`;
    }
    if (p.verdict === 'reject') return `Reviewed ${subject} and rejected it${concerns}`;
    return `Reviewed ${subject}, but the entry has no readable verdict`;
  };
}

function acceptance(p: Payload): Wording {
  const failed = count(p.criteria_failed);
  const total = count(p.criteria_total);
  switch (p.verdict) {
    case 'passed':
      return total !== null && count(p.criteria_passed) === total && total > 0
        ? `Acceptance checks passed: ${countWord(total)} of ${countWord(total)}`
        : 'Acceptance checks were recorded as passed';
    case 'failed':
      return {
        failed:
          failed && total
            ? `Acceptance checks failed: ${countWord(failed)} of ${countWord(total)}`
            : 'Acceptance checks failed',
      };
    case 'not_validated':
      return 'Acceptance checks finished without checking anything';
    case 'undecidable':
      return "Acceptance checks couldn't reach an answer";
    default:
      return "Recorded an acceptance result this page can't read";
  }
}

function deployment(p: Payload): Wording {
  const where = token(p.environment) ? ` to ${token(p.environment)}` : '';
  switch (p.outcome) {
    case 'succeeded':
      return `Deployment${where} was reported as done`;
    case 'failed':
      return { failed: `Deployment${where} failed` };
    case 'partial':
      return { failed: `Deployment${where} was only partly done` };
    case 'rolled_back':
      return { failed: `Deployment${where} was rolled back` };
    default:
      return `Recorded a deployment result${where}`;
  }
}

function policy(p: Payload): Wording {
  const violations = counted(p.violations, 'rule');
  if (p.passed === false) {
    return {
      failed:
        violations && Array.isArray(p.violations) && p.violations.length > 0
          ? `The change broke ${violations}`
          : 'The change failed the rules check',
    };
  }
  if (typeof p.skip_reason === 'string' && p.skip_reason) return 'Skipped the rules check';
  if (p.passed === true) return 'The change passed the rules check';
  return 'Checked the change against the rules';
}

function filesAsked(p: Payload): Wording {
  const files = counted(p.paths, 'more file');
  return files ? `Asked to change ${files}` : 'Asked to change more files';
}

function filesAnswered(p: Payload): Wording {
  if (p.decision === 'approved') return 'Allowed the agent to change more files';
  if (p.decision === 'denied') return 'Denied the request to change more files';
  return "Answered a request to change more files, but the entry doesn't say how";
}

const DESCRIBE: Record<string, Describe> = {
  // Decisions
  approval_submitted: approval,
  approval_granted: (_, c) => `Approved ${own(STEP, c.stageType) ?? 'a step that was waiting'}`,
  approval_rejected: (_, c) => `Rejected ${own(STEP, c.stageType) ?? 'a step that was waiting'}`,
  approval_predicate_rejected: () => ({
    failed: "Tried to approve, but the rules didn't allow it",
  }),
  concern_waived: (p) => `Waived a reviewer's concern${underLimits(p)}`,
  concern_deferred: (p) =>
    count(p.issue_number)
      ? `Deferred a concern to issue #${count(p.issue_number)}`
      : 'Deferred a concern to a follow-up',
  concern_resolved_with_evidence: () => 'Marked a concern as resolved, with evidence',
  concern_waive_proposed: () => 'Proposed waiving a concern',
  concern_waive_proposal_rejected: () => 'Turned down a proposal to waive a concern',
  concern_waive_failed: () => ({ failed: "Tried to waive a concern, but it wasn't waived" }),
  scope_amendment_requested: filesAsked,
  scope_amendment_decided: filesAnswered,
  scope_amendment_refused: () => ({ failed: 'Refused a request to change more files' }),
  scope_amendment_lapsed: () => 'A request to change more files lapsed without an answer',
  scope_completeness_parked: () => 'Paused, because planned files or checks were missing',
  scope_completeness_exempted: () => 'Accepted the change without the missing planned items',
  scope_completeness_amended: () => 'Allowed more files, so the build can run again',
  scope_completeness_failed: () => ({ failed: 'Failed the build over missing planned items' }),
  acceptance_triage_arbitrated: () => 'Decided what to do about the acceptance checks',
  clarification_requested: () => 'The planner asked questions before planning',
  clarification_answered: (p) => {
    const answers = Array.isArray(p.answers) ? p.answers.length : 0;
    return answers > 0
      ? `Answered ${counted(answers, 'question')} for the planner`
      : "Answered the planner's questions";
  },
  operator_commit_vouched: () => 'Vouched for a commit on the branch',
  refinement_draft_approved: () => 'Approved a draft epic',
  refinement_draft_rejected: () => 'Rejected a draft epic',

  // Planning and building
  run_created: () => 'Started a piece of work',
  run_dispatched: () => 'Received a request to start work',
  run_completed: () => 'Finished the work',
  run_revived: () => 'Reopened work that had failed',
  plan_generated: () => 'A plan was written',
  plan_revised: () => 'The plan was revised',
  plan_reviewed: review('the plan'),
  implement_reviewed: review('the change'),
  plan_review_started: () => 'Started reviewing the plan',
  implement_review_started: () => 'Started reviewing the change',
  plan_review_failed: () => ({ failed: "A review of the plan didn't finish" }),
  implement_review_failed: () => ({ failed: "A review of the change didn't finish" }),
  plan_review_skipped: () => 'Skipped a review of the plan',
  implement_review_skipped: () => 'Skipped a review of the change',
  pull_request_opened: (p) => {
    const files = counted(p.files_changed_count, 'file');
    return `Opened ${pullRequest(p)}${files ? `, changing ${files}` : ''}`;
  },
  pull_request_failed: () => ({ failed: 'A build attempt failed' }),
  stage_dispatched: () => 'Started a step',
  stage_succeeded: () => 'Finished a step',
  stage_failed: () => ({ failed: 'A step failed' }),
  stage_retried: () => 'Retried a failed step',
  stage_override_retried: () => 'Retried a step that had broken a rule',
  stage_failed_awaiting_operator: () => ({ failed: 'A failed step is waiting for someone to act' }),
  stage_fixup_triggered: () => 'Sent the change back to the agent for fixes',
  fixup_pushed: (p) => {
    const files = counted(p.files_changed_count, 'file');
    return `Pushed fixes${files ? ` to ${files}` : ''}`;
  },
  fixup_no_changes: () => 'Finished a round of fixes without changing anything',
  policy_evaluated: policy,
  trace_uploaded: () => "Saved an agent's activity log",
  branch_rebased: () => 'Updated the branch from its base',
  work_item_filed: (p) =>
    count(p.created_number) ? `Filed issue #${count(p.created_number)}` : 'Filed an issue',

  // Checks
  acceptance_dispatched: () => 'Started the acceptance checks',
  acceptance_outcome_recorded: acceptance,
  acceptance_reopened: () => 'Reopened the acceptance checks',
  acceptance_skipped_out_of_scope: () => 'Skipped the acceptance checks',
  ci_retry_exhausted: (p) => ({
    failed: `A CI check failed on ${pullRequest(p)}, and no automatic retries are left`,
  }),
  ci_failure_retry_dispatched: () => 'Started another attempt after a CI check failed',

  // Merging
  merge_verdict_recorded: () => 'Recorded a decision to merge',
  merge_queue_entered: () => 'Asked to merge, and joined the merge queue',
  merge_queue_merged: () => 'The merge queue merged the pull request',
  merge_queue_ejected: () => ({ failed: 'Removed from the merge queue without merging' }),
  merge_overlap_overridden: () => 'Chose to merge despite an overlap with other work',
  merge_observation_recorded: () => 'Recorded afterwards that the pull request had merged',
  pr_merged: (p) => `${cap(pullRequest(p))} was merged`,
  pr_closed_without_merge: (p) => `${cap(pullRequest(p))} was closed without merging`,
  pr_approved_on_github: (p) => `Approved ${pullRequest(p)} on GitHub`,
  pr_review_submitted: (p) =>
    p.state === 'changes_requested'
      ? `Asked for changes on ${pullRequest(p)}`
      : `Commented on ${pullRequest(p)}`,
  run_merge_reverted: () => 'A merged change was reverted',

  // Deploying and releasing
  deployment_dispatched: () => 'Started a deployment',
  deployment_dispatch_failed: () => ({ failed: "A deployment didn't start" }),
  deployment_outcome_recorded: deployment,
  deployment_rollback_initiated: () => 'Started rolling back a deployment',
  deployment_rollback_completed: () => 'Finished rolling back a deployment',
  release_cut: () => 'Prepared a release',
  release_published: () => 'Published a release',

  // Campaigns
  campaign_issue_started: () => 'Started a campaign item',
  campaign_issue_settled: () => 'Recorded a result for a campaign item',
  campaign_paused: () => 'A campaign paused',
  campaign_cancelled: () => 'Cancelled a campaign',
  campaign_items_appended: () => 'Added items to a campaign',
  campaign_item_added: () => 'Added an item to a campaign',

  // Captain, limits and access
  captain_assigned: (p) =>
    token(p.previous_captain)
      ? `Became captain, taking over from ${token(p.previous_captain)}`
      : 'Became captain',
  captain_claimed: () => 'Claimed the captain role',
  captain_relinquished: () => 'Gave up the captain role',
  captain_handover_offered: (p) =>
    token(p.successor) ? `Offered the captain role to ${token(p.successor)}` : 'Offered a handover',
  captain_handover_withdrawn: () => 'Withdrew a handover offer',
  captain_request_raised: () => 'Asked the captain for something',
  captain_request_answered: () => 'Answered a request to the captain',
  captain_request_dismissed: () => 'Dismissed a request to the captain',
  captain_request_withdrawn: () => 'Withdrew a request to the captain',
  delegation_confirmed: () => 'Confirmed the agent limits',
  delegation_lower_proposed: () => 'Proposed giving agents less freedom',
  repository_all_stop_engaged: () => 'Stopped all work in the repository',
  repository_all_stop_released: () => 'Lifted the stop on work in the repository',
  run_dispatch_hold_set: () => 'Put a hold on the work',
  run_dispatch_hold_cleared: () => 'Lifted the hold on the work',
  first_officer_seat_attached: () => 'Gave an agent a first officer seat',
  first_officer_seat_retired: () => 'A first officer seat ended',
  api_token_issued: () => 'Created an API token',
  api_token_revoked: () => 'Revoked an API token',
  mcp_token_issued: () => 'Gave an agent a token for its work',
  installation_token_issued: () => 'Gave the runner a repository token',
  signing_key_issued: () => 'Issued a key for signing the work of the run',
  oauth_signin: () => 'Signed in',
  permission_drift_detected: () => 'A check found that the change widens permissions',

  // Cost
  cost_recorded: () => "Recorded the cost of an agent's work",
  run_budget_exceeded: () => ({ failed: 'The work went over its budget' }),
  stage_budget_exceeded: () => ({ failed: 'A step went over its budget' }),
  budget_alert: () => 'Raised a budget alert',
  spend_alert: () => 'Raised an alert about unusual spending',
};

/** "merge_queue_advanced" reads as "merge queue advanced". */
export function categoryName(category: string): string {
  return category.replaceAll('_', ' ').trim() || 'unnamed';
}

export function entrySentence(
  entry: Pick<AuditEntry, 'category' | 'payload'>,
  context: SentenceContext = {},
): EntrySentence {
  const describe = own(DESCRIBE, entry.category);
  if (!describe) {
    return {
      text: `Recorded an entry called “${categoryName(entry.category)}”`,
      known: false,
      failed: false,
    };
  }
  const wording = describe(payloadOf(entry), context);
  return typeof wording === 'string'
    ? { text: wording, known: true, failed: false }
    : { text: wording.failed, known: true, failed: true };
}

export type ActorKind = 'person' | 'agent' | 'system' | 'unknown';

export interface EntryActor {
  kind: ActorKind;
  /** Null when the entry names nobody. */
  name: string | null;
  /** "octocat (person)", for rows and facts. */
  label: string;
}

/*
 * Subjects that belong to agents, as isAgentSubject in
 * backend/internal/server/actor.go lists them. Some entries record the kind
 * `user` for whoever called, so the subject decides first.
 */
const AGENT_SUBJECTS = [
  'operator-agent/',
  'mcp:run:',
  'first_officer/',
  'host-dispatcher/',
  'watch/',
];

export function entryActor(
  entry: Pick<AuditEntry, 'actor_kind' | 'actor_subject' | 'category' | 'payload'>,
): EntryActor {
  const subject = entry.actor_subject?.trim() || null;
  const kind: string | null = entry.actor_kind;
  const isReview = entry.category === 'plan_reviewed' || entry.category === 'implement_reviewed';
  const payload = payloadOf(entry);

  // Fishhawk writes the entry for a review, but the payload says who reviewed.
  if (isReview && payload.reviewer_kind === 'agent') {
    const model = token(payload.reviewer_model);
    return {
      kind: 'agent',
      name: model,
      label: model ? `Reviewer ${model} (agent)` : 'A reviewer (agent)',
    };
  }
  if (kind === 'agent' || AGENT_SUBJECTS.some((prefix) => subject?.startsWith(prefix))) {
    return { kind: 'agent', name: subject, label: subject ? `${subject} (agent)` : 'An agent' };
  }
  if (kind === 'user') {
    if (!subject || subject === 'anonymous') {
      return { kind: 'unknown', name: null, label: "Someone who wasn't signed in" };
    }
    const name = subject.replace(/^github:/, '');
    return { kind: 'person', name, label: `${name} (person)` };
  }
  if (kind === 'system') return { kind: 'system', name: subject, label: 'Fishhawk (system)' };
  return {
    kind: 'unknown',
    name: subject,
    label: subject ? `${subject} (person or agent not recorded)` : 'Not recorded',
  };
}

const REASON_KEYS = [
  'rejection_comment',
  'comment',
  'reason',
  'override_reason',
  'overlap_reason',
  'evidence',
  'acknowledgment',
];

export interface EntryReason {
  label: string;
  text: string;
}

/** Free text in the entry, and whose words it is. Always render it as text. */
export function entryReason(
  entry: Pick<AuditEntry, 'actor_kind' | 'actor_subject' | 'category' | 'payload'>,
): EntryReason | null {
  const payload = payloadOf(entry);
  for (const key of REASON_KEYS) {
    const text = payload[key];
    if (typeof text !== 'string' || text.trim() === '') continue;
    const { kind } = entryActor(entry);
    if (kind === 'person') return { label: 'Their reason', text };
    if (kind === 'agent') return { label: 'Reason, written by an agent', text };
    return { label: 'Reason recorded', text };
  }
  return null;
}
