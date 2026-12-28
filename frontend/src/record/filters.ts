import type { AuditEntry } from '@/api/types';
import { categoryName, entrySentence } from './sentences';

/** One request per category, so each list stays short. */
export interface RecordFilter {
  /** Empty means every category. */
  categories: readonly string[];
  keep?: (entry: AuditEntry) => boolean;
}

interface NamedFilter extends RecordFilter {
  label: string;
  /** Exactly what the filter finds, because it isn't every related category. */
  covers: string;
}

// Bookkeeping that happens many times in every piece of work.
const ROUTINE = new Set([
  'trace_uploaded',
  'cost_recorded',
  'run_dispatched',
  'stage_dispatched',
  'stage_succeeded',
  'plan_review_started',
  'implement_review_started',
  'acceptance_dispatched',
  'branch_rebased',
  'campaign_issue_started',
  'campaign_issue_settled',
  'mcp_token_issued',
  'installation_token_issued',
  'signing_key_issued',
]);

/** The default. It says what it leaves out, and a failure is never routine. */
const MAIN: NamedFilter = {
  label: 'Main events',
  covers:
    'Leaves out routine entries, such as activity logs and costs, and entries this page has no words for. Choose Everything to see them.',
  categories: [],
  keep: (entry) => {
    const sentence = entrySentence(entry);
    return sentence.failed || (sentence.known && !ROUTINE.has(entry.category));
  },
};

export const FILTERS: Record<string, NamedFilter> = {
  decisions: {
    label: 'Decisions',
    covers:
      'Shows approvals and rejections, waived and deferred concerns, answers to file requests, questions and captain requests, choices about acceptance checks, and decisions to merge.',
    categories: [
      'approval_submitted',
      'concern_waived',
      'concern_deferred',
      'scope_amendment_decided',
      'scope_completeness_exempted',
      'acceptance_triage_arbitrated',
      'clarification_answered',
      'captain_request_answered',
      'merge_verdict_recorded',
      'merge_queue_entered',
    ],
  },
  failures: {
    label: 'Failures',
    covers:
      'Shows failed builds, rules, acceptance checks, deployments and reviews, CI checks with no retries left, work over budget, and removals from the merge queue.',
    categories: [
      'pull_request_failed',
      'policy_evaluated',
      'acceptance_outcome_recorded',
      'ci_retry_exhausted',
      'plan_review_failed',
      'implement_review_failed',
      'merge_queue_ejected',
      'deployment_dispatch_failed',
      'deployment_outcome_recorded',
      'run_budget_exceeded',
      'stage_budget_exceeded',
    ],
    keep: (entry) => entrySentence(entry).failed,
  },
  merges: {
    label: 'Merges',
    covers: 'Shows merged, closed and reverted pull requests, and removals from the merge queue.',
    categories: [
      'pr_merged',
      'merge_observation_recorded',
      'pr_closed_without_merge',
      'merge_queue_ejected',
      'run_merge_reverted',
    ],
  },
  agents: {
    label: 'Agent work',
    covers:
      'Shows plans, reviews, pull requests, fixes, acceptance results, and requests from agents.',
    categories: [
      'plan_generated',
      'plan_reviewed',
      'implement_reviewed',
      'pull_request_opened',
      'fixup_pushed',
      'acceptance_outcome_recorded',
      'scope_amendment_requested',
      'clarification_requested',
    ],
  },
  control: {
    label: 'Captain and access',
    covers: 'Shows changes of captain, agent limits, stops, and API tokens.',
    categories: [
      'captain_assigned',
      'captain_claimed',
      'captain_relinquished',
      'captain_handover_offered',
      'delegation_confirmed',
      'repository_all_stop_engaged',
      'repository_all_stop_released',
      'api_token_issued',
      'api_token_revoked',
    ],
  },
  all: { label: 'Everything', covers: '', categories: [] },
};

const ONE_CATEGORY = 'category:';

export interface FilterChoice extends RecordFilter {
  /** The value of the "Show" control; empty for the main events. */
  value: string;
  covers: string;
  options: { value: string; label: string }[];
}

/** Reads `?category=` from old links, else `?show=`. Anything else is the main events. */
export function filterFrom(params: URLSearchParams): FilterChoice {
  const options = Object.entries(FILTERS).map(([value, { label }]) => ({ value, label }));
  const category = params.get('category')?.trim();
  if (category) {
    const value = ONE_CATEGORY + category;
    const label = `Only “${categoryName(category)}”`;
    return {
      value,
      covers: `Shows only entries in the category ${category}.`,
      options: [...options, { value, label }],
      categories: [category],
    };
  }
  const show = params.get('show') ?? '';
  if (Object.hasOwn(FILTERS, show)) return { ...FILTERS[show], value: show, options };
  return { ...MAIN, value: '', options };
}

/** Applies a choice of the "Show" control to the address. */
export function withFilter(params: URLSearchParams, value: string): URLSearchParams {
  const next = new URLSearchParams(params);
  next.delete('category');
  next.delete('show');
  if (value.startsWith(ONE_CATEGORY)) next.set('category', value.slice(ONE_CATEGORY.length));
  else if (value) next.set('show', value);
  return next;
}
