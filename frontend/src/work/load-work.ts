import { api } from '@/api/client';
import type { AttentionItem, Run, Stage } from '@/api/types';
import { readAcceptance, type AcceptanceReader } from './acceptance-result';
import type { MergeState } from './steps';

export interface Work {
  run: Run;
  /** Null when the steps couldn't be read. */
  stages: Stage[] | null;
  merge: MergeState;
  acceptance: AcceptanceReader;
  /** What waits for a person here. */
  decisions: AttentionItem[];
  /** False when the queue failed or was incomplete, so none may be missing. */
  decisionsComplete: boolean;
}

const MERGE_EVENTS: [category: string, state: MergeState][] = [
  ['pr_merged', 'merged'],
  ['merge_observation_recorded', 'merged'],
  ['pr_closed_without_merge', 'closed'],
];

/** Merged wins over closed. A failed read can hide either, so it is never "not merged". */
async function readMerge(runId: string): Promise<MergeState> {
  const reads = await Promise.allSettled(
    MERGE_EVENTS.map(([category]) => api.listRunAudit(runId, { category, limit: 1 })),
  );
  let failed = false;
  for (const [i, read] of reads.entries()) {
    if (read.status === 'rejected') failed = true;
    else if (read.value.items.length > 0) {
      // A failed read of a merge event could still outrank "closed".
      return MERGE_EVENTS[i][1] === 'closed' && failed ? 'unknown' : MERGE_EVENTS[i][1];
    }
  }
  return failed ? 'unknown' : 'not_merged';
}

/** The ids of this work and its parts. Null when the parts couldn't be read. */
async function familyOf(run: Run, stages: Stage[] | null): Promise<Set<string> | null> {
  const family = new Set([run.id]);
  // Only work that was split has parts, and they share its trigger.
  const split = !stages || stages.some((s) => (s.state as string) === 'awaiting_children');
  if (!split) return family;
  if (!run.trigger_ref) return null;
  try {
    const { items, next_cursor: more } = await api.listRuns({
      repo: run.repo,
      triggerRef: run.trigger_ref,
      limit: 200,
    });
    for (const other of items) if (other.decomposed_from === run.id) family.add(other.id);
    return more ? null : family;
  } catch {
    return null;
  }
}

const isLive = (run: Run) => run.state === 'pending' || run.state === 'running';

/** Each read fails on its own. Only a missing run leaves nothing to show. */
export async function loadWork(runId: string): Promise<Work> {
  const [run, stages, merge, acceptance, queue] = await Promise.all([
    api.getRun(runId),
    api.listRunStages(runId).then(
      (r) => r.items,
      () => null,
    ),
    readMerge(runId),
    readAcceptance(runId),
    api.listAttention({ limit: 500 }).catch(() => null),
  ]);
  const family = await familyOf(run, stages);
  const ids = family ?? new Set([runId]);
  return {
    run,
    stages,
    acceptance,
    // Reopening a pull request can bring back work whose close is on record.
    merge: merge === 'closed' && isLive(run) ? 'not_merged' : merge,
    decisions: queue?.items.filter((item) => !!item.run_id && ids.has(item.run_id)) ?? [],
    decisionsComplete:
      family !== null && queue !== null && !queue.truncated && queue.degraded.length === 0,
  };
}
