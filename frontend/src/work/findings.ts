import type { GateReviewVerdict, GateViewConcern, GateViewSettledConcern } from '@/api/types';
import type { StateLabel } from '@/lib/state-labels';
import {
  ledgerConcern,
  openConcern,
  type JoinedConcern,
  type JoinedVerdict,
} from '@/run-narrative/narrative';
import { resultsOf, type ReviewHistory } from './review-history';

export interface Finding extends JoinedConcern {
  reviewer: string;
  about: 'plan' | 'implement';
  sequence?: number;
  ledgerOnly?: boolean;
}

const SEVERITY: Record<string, number> = { critical: 0, high: 1, medium: 2, low: 3 };

// A child can supply a ledger row whose sequence belongs to a different record.
function raisingReview(
  row: GateViewConcern,
  verdicts: readonly JoinedVerdict[],
  changes: GateReviewVerdict[],
) {
  const origin = row.origin_review_sequence;
  const reviewer = row.reviewer_model ?? '';
  const audit = verdicts.find(
    (v) => v.sequence === origin && v.stageKind === row.stage_kind && v.reviewerModel === reviewer,
  );
  if (audit) return audit.sequence;
  if (row.stage_kind === 'implement') {
    return changes.find((v) => v.sequence === origin && (v.reviewer_model ?? '') === reviewer)
      ?.sequence;
  }
}

/** Most severe first, and still open before settled. An unknown severity comes first. */
export function findingsOf(verdicts: readonly JoinedVerdict[], history: ReviewHistory): Finding[] {
  const findings: Finding[] = verdicts.flatMap((v) =>
    v.concerns.map((c) => ({
      ...c,
      reviewer: v.reviewerModel || 'A reviewer',
      about: v.stageKind,
      sequence: v.sequence,
    })),
  );
  const seen = new Set(findings.map((f) => f.concernId));
  function add(row: GateViewSettledConcern, concern: JoinedConcern, sequence?: number) {
    if (seen.has(row.id)) return;
    seen.add(row.id);
    findings.push({
      ...concern,
      reviewer: row.reviewer_model || 'A reviewer',
      about: row.stage_kind,
      ledgerOnly: true,
      sequence,
    });
  }
  const changes = [...resultsOf(history).map((r) => r.verdict), ...history.unmatched];
  for (const row of history.gate?.open ?? []) {
    add(row, openConcern(row), raisingReview(row, verdicts, changes));
  }
  for (const row of history.gate?.settled ?? []) add(row, ledgerConcern(row));
  return findings.sort(
    (a, b) =>
      (SEVERITY[a.severity] ?? -1) - (SEVERITY[b.severity] ?? -1) ||
      Number(isSettled(a)) - Number(isSettled(b)),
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
