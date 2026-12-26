import type { FailureCategory, Run, Stage } from '@/api/types';
import { stateLabel, type StateLabel } from '@/lib/state-labels';
import { acceptanceLabel, type AcceptanceReader } from './acceptance-result';

export type MergeState = 'merged' | 'closed' | 'not_merged' | 'unknown';

export interface Step {
  name: string;
  state: StateLabel;
  stage?: Stage;
}

// The wire also carries `acceptance`, which the Stage type doesn't list.
const STEPS: [name: string, types: string[]][] = [
  ['Plan', ['plan']],
  ['Build', ['implement']],
  ['Check', ['review', 'acceptance']],
];

const SETTLED = new Set(['succeeded', 'superseded', 'cancelled']);

/** In order. A workflow can have several stages of a type, and each one counts. */
export function inOrder(stages: readonly Stage[]): Stage[] {
  return [...stages].sort((a, b) => a.sequence - b.sequence);
}

export const lastOfType = (stages: readonly Stage[], type: string): Stage | undefined =>
  inOrder(stages)
    .filter((s) => s.type === type)
    .at(-1);

function labelOf(stage: Stage, acceptance: AcceptanceReader): StateLabel {
  const type: string = stage.type;
  return (
    (type === 'acceptance' &&
      stage.state === 'succeeded' &&
      acceptanceLabel(acceptance(stage.id))) ||
    stateLabel(stage.state, type)
  );
}

/** The stage that says where a step stands: a failure first, then whatever isn't settled. */
function deciding(stages: Stage[], acceptance: AcceptanceReader): Stage | undefined {
  const tone = (s: Stage) => labelOf(s, acceptance).tone;
  return (
    stages.find((s) => tone(s) === 'failed') ??
    stages.find((s) => tone(s) === 'needs-you') ??
    stages.find((s) => !SETTLED.has(s.state) && s.state !== 'pending') ??
    stages.find((s) => !SETTLED.has(s.state)) ??
    stages.find((s) => tone(s) === 'warning') ??
    stages.find((s) => s.state === 'succeeded') ??
    stages.at(-1)
  );
}

function mergeLabel(merge: MergeState): StateLabel {
  switch (merge) {
    case 'merged':
      return stateLabel('succeeded');
    case 'closed':
      return { label: 'Closed without merging', tone: 'muted' };
    case 'not_merged':
      return { label: 'Not merged', tone: 'muted' };
    case 'unknown':
      return stateLabel('unknown');
  }
}

/** Only the steps this work has. A step is never left out because its state is unknown. */
export function stepsOf(
  stages: readonly Stage[],
  merge: MergeState,
  acceptance: AcceptanceReader,
): Step[] {
  const all = inOrder(stages);
  const steps: Step[] = [];
  const used = new Set<string>(['deploy']);
  for (const [name, types] of STEPS) {
    types.forEach((t) => used.add(t));
    const stage = deciding(
      all.filter((s) => types.includes(s.type)),
      acceptance,
    );
    if (stage) steps.push({ name, stage, state: labelOf(stage, acceptance) });
  }
  if (all.some((s) => s.type === 'implement') || merge === 'merged' || merge === 'closed') {
    steps.push({ name: 'Merge', state: mergeLabel(merge) });
  }
  // Each deploy goes somewhere else, so one never speaks for another.
  const deploys = all.filter((s) => s.type === 'deploy');
  for (const [i, stage] of deploys.entries()) {
    const name = deploys.length > 1 ? `Deploy ${i + 1} of ${deploys.length}` : 'Deploy';
    steps.push({ name, stage, state: stateLabel(stage.state, stage.type) });
  }
  for (const stage of all.filter((s) => !used.has(s.type))) {
    steps.push({ name: stageName(stage.type), stage, state: stateLabel(stage.state) });
  }
  return steps;
}

const STAGE_NAMES: Record<string, string> = {
  plan: 'Planning',
  implement: 'Building',
  review: 'Review',
  acceptance: 'Acceptance checks',
  deploy: 'Deploying',
};

export function stageName(type: string): string {
  return Object.hasOwn(STAGE_NAMES, type) ? STAGE_NAMES[type] : `Step "${type}"`;
}

const FAILURES: Record<FailureCategory, string> = {
  A: 'The agent failed.',
  B: 'The work broke one of the rules.',
  C: 'The system it runs on failed.',
  D: 'It was rejected, or nobody answered in time.',
};

export function failureSentence(stage: Stage): string {
  const why = stage.failure_category ? FAILURES[stage.failure_category] : undefined;
  return `${stageName(stage.type)} failed. ${why ?? 'Fishhawk has no category for the cause.'}`;
}

/** Nothing more happens in this step, whatever its label says. */
const isOver = (step: Step) =>
  step.state.label === 'Done' ||
  (!!step.stage && SETTLED.has(step.stage.state) && step.state.tone !== 'failed');

/** One sentence on how the work is going, from recorded states only. */
export function progressSentence(run: Run, steps: Step[] | null, merge: MergeState): string {
  if (run.state === 'cancelled') return 'This work was cancelled.';
  if (merge === 'merged') return 'This has been merged.';
  if (merge === 'closed') return 'The pull request was closed without merging.';
  if (run.state === 'failed') return 'This work has stopped.';
  if (run.state === 'succeeded') return 'Every step has finished.';
  if (run.state === 'pending') return "This hasn't started yet.";
  const current = steps?.find((s) => !isOver(s));
  if (!current) return 'This is in progress.';
  return `${current.name}: ${current.state.label[0].toLowerCase()}${current.state.label.slice(1)}.`;
}
