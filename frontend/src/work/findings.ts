import type { StateLabel } from '@/lib/state-labels';
import type { JoinedConcern, JoinedVerdict } from '@/run-narrative/narrative';

export interface Finding extends JoinedConcern {
  reviewer: string;
  about: 'plan' | 'implement';
  sequence: number;
}

const SEVERITY: Record<string, number> = { critical: 0, high: 1, medium: 2, low: 3 };

/** Most severe first, and still open before settled. An unknown severity comes first. */
export function findingsOf(verdicts: readonly JoinedVerdict[]): Finding[] {
  return verdicts
    .flatMap((v) =>
      v.concerns.map((c) => ({
        ...c,
        reviewer: v.reviewerModel || 'A reviewer',
        about: v.stageKind,
        sequence: v.sequence,
      })),
    )
    .sort(
      (a, b) =>
        (SEVERITY[a.severity] ?? -1) - (SEVERITY[b.severity] ?? -1) ||
        Number(isSettled(a)) - Number(isSettled(b)) ||
        b.sequence - a.sequence,
    );
}

const SETTLED = new Set([
  'addressed',
  'waived',
  'deferred',
  'superseded',
  'addressed_by_condition',
]);

export function isSettled(finding: Pick<Finding, 'lifecycle'>): boolean {
  return SETTLED.has(finding.lifecycle);
}

export function findingState(finding: Finding): StateLabel {
  switch (finding.lifecycle) {
    case 'raised':
      return { label: 'Open', tone: 'warning', mark: '!' };
    case 'reopened':
      return { label: 'Open again', tone: 'warning', mark: '!' };
    case 'addressed_pending':
      return { label: 'Fix not yet confirmed', tone: 'warning', mark: '!' };
    case 'addressed':
      return { label: 'Marked fixed', tone: 'muted' };
    case 'waived':
      return { label: 'Waived', tone: 'muted' };
    case 'deferred':
      return { label: 'Moved to a follow-up', tone: 'muted' };
    case 'addressed_by_condition':
      return { label: 'Covered by an approval condition', tone: 'muted' };
    case 'superseded':
      return { label: 'No longer applies', tone: 'muted' };
    case 'unmatched':
    case 'unavailable':
    case 'unknown_state':
      return { label: 'Unknown state', tone: 'warning', mark: '!' };
  }
}
