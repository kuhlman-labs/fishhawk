import type { AutonomyTier, RepoDelegationAction, RepoDelegationWorkflow } from '@/api/captain';
import { plainId } from '@/lib/words';

/*
 * Agent limits in plain sentences. Anything this file doesn't recognize is
 * reported as unknown, never as allowed or refused.
 */

/** The five actions every kind of work has an answer for, in the order work reaches them. */
export const MAIN_ACTIONS = ['approve', 'fixup', 'retry', 'waive', 'merge'] as const;

const ACTIONS: Record<string, string> = {
  approve: 'Approve work',
  fixup: 'Fix what reviewers raise',
  retry: 'Retry a failed step',
  waive: 'Waive a concern',
  merge: 'Merge',
  hygiene: 'Tidy the backlog',
  ordering: 'Reorder the backlog',
  dedup: 'Close duplicate issues',
  scoping: 'Split or close issues',
  milestone: 'Plan a release',
};

const CONDITIONS: Record<string, string> = {
  clean_dual_approval: 'when every reviewer approves and no concern is open',
  convergent_concerns: 'when a concern is open and no reviewer rejected the work',
  solo_low: 'when it is the only open concern and its severity is low',
  infra_flake: 'when the failure came from the system, not the work',
  gates_resolved_ci_green:
    'when nothing waits for approval, no concern is open and required checks pass',
  objective_reversible: 'for clear-cut fixes that can be undone',
};

const EVENTS: Record<string, string> = {
  reviewer_reject: 'a reviewer rejecting the work',
  advisory_reviewer_reject: 'any reviewer rejecting the work',
  gating_reviewer_reject: 'a rejection that blocks the work',
  plan_rejection: 'a rejected plan',
  scope_amendment: 'a request to change more files',
  budget_override: 'going over budget',
  policy_override: 'overriding a rule',
  exception_request: 'a request for an exception',
  requirement_arbitration: 'a disagreement about a requirement',
  clarification_request: 'a question about the issue',
};

export const LEVELS: Record<AutonomyTier, string> = {
  low: 'Low: a person decides',
  medium: 'Medium: agents may approve, fix and retry on conditions',
  high: 'High: agents may also waive and merge on conditions',
};

const own = (words: Record<string, string>, key: string) =>
  Object.hasOwn(words, key) ? words[key] : undefined;

export const actionName = (action: string) => own(ACTIONS, action) ?? plainId(action);
export const eventName = (event: string) => own(EVENTS, event) ?? plainId(event);

export function answerFor({ mode, condition, min_severity }: RepoDelegationAction): string {
  if (mode === 'gated') return 'No. A person decides.';
  if (mode === 'report') return 'No. Agents suggest, and a person decides.';
  if (mode !== 'auto') return `Unknown. Fishhawk reported "${String(mode)}".`;
  if (!condition) return 'Yes. No condition was reported.';
  const when = own(CONDITIONS, condition) ?? `on a condition this page doesn't know: ${condition}`;
  return `Yes, ${when}${min_severity ? `, from ${min_severity} severity up` : ''}.`;
}

export interface ActionAnswer {
  action: string;
  answer: string;
  allowed: boolean;
}

/** Every answer for one kind of work, main actions first. */
export function answersFor(workflow: RepoDelegationWorkflow): ActionAnswer[] {
  const { matrix } = workflow;
  const main = MAIN_ACTIONS.map((action) => {
    const found = matrix.find((a) => a.action === action);
    if (found) return { action, answer: answerFor(found), allowed: found.mode === 'auto' };
    // No rules at all means nothing was handed to agents. A gap in the rules is unknown.
    const answer = matrix.length === 0 ? 'No. A person decides.' : 'Unknown. Fishhawk left it out.';
    return { action, answer, allowed: false };
  });
  const others = matrix
    .filter((a) => !(MAIN_ACTIONS as readonly string[]).includes(a.action))
    .map((a) => ({ action: a.action, answer: answerFor(a), allowed: a.mode === 'auto' }));
  return [...main, ...others];
}

export interface CombinedAnswer {
  action: string;
  /** One entry for each different answer, with the kinds of work it covers. */
  answers: { answer: string; allowed: boolean; workflows: string[] }[];
}

/*
 * One row per action across every kind of work, so ten matrices read as five
 * sentences. Other actions appear only where agents may act or it is unknown.
 */
export function combinedAnswers(workflows: RepoDelegationWorkflow[]): CombinedAnswer[] {
  const rows = new Map<string, CombinedAnswer>();
  for (const workflow of workflows) {
    for (const { action, answer, allowed } of answersFor(workflow)) {
      const main = (MAIN_ACTIONS as readonly string[]).includes(action);
      if (!main && answer.startsWith('No.')) continue;
      const row = rows.get(action) ?? { action, answers: [] };
      rows.set(action, row);
      const same = row.answers.find((a) => a.answer === answer);
      if (same) same.workflows.push(workflow.id);
      else row.answers.push({ answer, allowed, workflows: [workflow.id] });
    }
  }
  for (const row of rows.values()) {
    row.answers.sort((a, b) => Number(b.allowed) - Number(a.allowed));
  }
  return [...rows.values()];
}

const RANK: Record<AutonomyTier, number> = { low: 0, medium: 1, high: 2 };
const LEVELS_DOWN: AutonomyTier[] = ['high', 'medium', 'low'];

/** Levels strictly below `current`. None when the rules don't declare one. */
export function levelsBelow(current: AutonomyTier | undefined): AutonomyTier[] {
  return current ? LEVELS_DOWN.filter((level) => RANK[level] < RANK[current]) : [];
}

/*
 * What a file limit may allow. Beside a lower overall level it can match that
 * level. On its own it has to be below today's level, or it changes nothing and
 * the server refuses it.
 */
export function fileLimitLevels(
  current: AutonomyTier | undefined,
  proposed: AutonomyTier | '',
): AutonomyTier[] {
  if (proposed === '') return levelsBelow(current);
  return LEVELS_DOWN.filter((level) => RANK[level] <= RANK[proposed]);
}
