/*
 * The words the UI uses for server states (STYLE_GUIDE.md, "Words for
 * states"). Raw API values appear only in raw data.
 */
export type Tone = 'muted' | 'needs-you' | 'failed' | 'warning';

export interface StateLabel {
  label: string;
  tone: Tone;
  /** Shown beside the word, so color never carries the meaning alone. */
  mark?: '!' | '✕';
}

const LABELS: Record<string, StateLabel> = {
  pending: { label: 'Not started', tone: 'muted' },
  dispatched: { label: 'Starting', tone: 'muted' },
  awaiting_host_dispatch: { label: 'Waiting to start', tone: 'muted' },
  awaiting_children: { label: 'Waiting for other work', tone: 'muted' },
  awaiting_approval: { label: 'Needs a person', tone: 'needs-you' },
  awaiting_deploy_approval: { label: 'Needs a person', tone: 'needs-you' },
  awaiting_input: { label: 'Needs a person', tone: 'needs-you' },
  awaiting_scope_decision: { label: 'Needs a person', tone: 'needs-you' },
  awaiting_human: { label: 'Needs a person', tone: 'needs-you' },
  awaiting_deployment: { label: 'Deploying', tone: 'muted' },
  blocked: { label: 'Waiting for other work', tone: 'muted' },
  paused: { label: 'Paused', tone: 'muted' },
  replanning: { label: 'Replanning', tone: 'muted' },
  succeeded: { label: 'Done', tone: 'muted' },
  failed: { label: 'Failed', tone: 'failed', mark: '✕' },
  cancelled: { label: 'Cancelled', tone: 'muted' },
  superseded: { label: 'No longer needed', tone: 'muted' },
};

const RUNNING: Record<string, string> = {
  plan: 'Planning',
  implement: 'Building',
  build: 'Building',
  review: 'Checking',
  acceptance: 'Checking',
  check: 'Checking',
  merge: 'Merging',
  deploy: 'Deploying',
};

const UNKNOWN: StateLabel = { label: 'Unknown state', tone: 'warning', mark: '!' };

/** `step` names the stage or step that is running, when it is known. */
export function stateLabel(state: string, step?: string): StateLabel {
  if (state === 'running') {
    return { label: (step && RUNNING[step]) || 'In progress', tone: 'muted' };
  }
  return Object.hasOwn(LABELS, state) ? LABELS[state] : UNKNOWN;
}

export const TONE_CLASS: Record<Tone, string> = {
  muted: 'text-muted',
  'needs-you': 'text-needs-you font-semibold',
  failed: 'text-failed font-semibold',
  warning: 'text-warning font-semibold',
};
