import { api } from '@/api/client';
import type { AuditEntry } from '@/api/types';
import type { StateLabel } from '@/lib/state-labels';
import { latestAcceptanceOutcome } from '@/run-narrative/narrative';

/*
 * What the acceptance checks concluded. The stage itself ends as `succeeded`
 * even when the checks failed, so its state never answers this.
 */
export type AcceptanceResult =
  | 'passed'
  | 'failed'
  /** They failed, and someone accepted the work anyway. */
  | 'accepted'
  | 'undecidable'
  | 'not_validated'
  /** The plan had nothing these checks could observe. */
  | 'skipped'
  | 'none'
  | 'unknown';

/** The result of one acceptance stage. Without an id, the newest of any stage. */
export type AcceptanceReader = (stageId?: string) => AcceptanceResult;

/** Reads every result once. A failed or partial read is `unknown`, never `none`. */
export async function readAcceptance(runId: string): Promise<AcceptanceReader> {
  let lists: AuditEntry[][];
  try {
    const reads = await Promise.all(
      [
        'acceptance_outcome_recorded',
        'acceptance_triage_arbitrated',
        'acceptance_verdict_unshipped',
        'acceptance_skipped_out_of_scope',
      ].map((category) => api.listRunAudit(runId, { category, limit: 500 })),
    );
    // Entries arrive oldest first, so a further page could hold a newer result.
    if (reads.some((r) => r.next_cursor)) return () => 'unknown';
    lists = reads.map((r) => r.items);
  } catch {
    return () => 'unknown';
  }
  return (stageId) => {
    const [outcomes, accepted, unshipped, skipped] = lists.map((entries) =>
      entries.filter((e) => !stageId || !e.stage_id || e.stage_id === stageId),
    );
    const last = newestSequence(outcomes);
    // The checks ran again and their result never arrived, so an older one doesn't count.
    if (newestSequence(unshipped) > last) return 'none';
    if (outcomes.length === 0) return skipped.length > 0 ? 'skipped' : 'none';
    const outcome = latestAcceptanceOutcome(outcomes);
    if (!outcome || outcome.sequence !== last) return 'unknown';
    switch (outcome.verdict) {
      case 'failed':
        return accepted.some((e) => acceptedSequence(e) === last) ? 'accepted' : 'failed';
      case 'passed':
      case 'undecidable':
      case 'not_validated':
        return outcome.verdict;
      default:
        return 'unknown';
    }
  };
}

const newestSequence = (entries: readonly AuditEntry[]) =>
  Math.max(-1, ...entries.map((e) => e.sequence));

/** The failure that someone accepted. A later failure needs its own answer. */
const acceptedSequence = (entry: AuditEntry) =>
  (entry.payload as { outcome_sequence?: unknown } | null)?.outcome_sequence;

const LABELS: Record<Exclude<AcceptanceResult, 'passed'>, StateLabel> = {
  failed: { label: 'Failed', tone: 'failed', mark: '✕' },
  accepted: { label: 'Failed, then accepted', tone: 'warning', mark: '!' },
  undecidable: { label: "Couldn't tell", tone: 'warning', mark: '!' },
  not_validated: { label: 'Nothing checked', tone: 'warning', mark: '!' },
  skipped: { label: 'Not needed', tone: 'muted' },
  none: { label: 'No result', tone: 'warning', mark: '!' },
  unknown: { label: 'Unknown result', tone: 'warning', mark: '!' },
};

/** The label for finished acceptance checks; undefined when they passed. */
export function acceptanceLabel(result: AcceptanceResult): StateLabel | undefined {
  return result === 'passed' ? undefined : LABELS[result];
}

const SENTENCES: Record<AcceptanceResult, string> = {
  passed: 'The acceptance checks passed.',
  failed: 'The acceptance checks failed.',
  accepted: 'The acceptance checks failed, and someone accepted the work anyway.',
  undecidable: "The acceptance checks finished, but couldn't decide whether the work is right.",
  not_validated: 'The acceptance checks finished without checking anything.',
  skipped: 'The plan had nothing for the acceptance checks to test, so they were skipped.',
  none: 'The acceptance checks have no result.',
  unknown: "The result of the acceptance checks couldn't be read.",
};

export const acceptanceSentence = (result: AcceptanceResult) => SENTENCES[result];
