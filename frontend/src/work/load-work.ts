import { api } from '@/api/client';
import type { AttentionItem, Run, Stage } from '@/api/types';
import type { MergeState } from './steps';

export interface Work {
  run: Run;
  /** Null when the steps couldn't be read. */
  stages: Stage[] | null;
  merge: MergeState;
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

const isLive = (run: Run) => run.state === 'pending' || run.state === 'running';

/** Each read fails on its own. Only a missing run leaves nothing to show. */
export async function loadWork(runId: string): Promise<Work> {
  const [run, stages, merge, queue] = await Promise.all([
    api.getRun(runId),
    api.listRunStages(runId).then(
      (r) => r.items,
      () => null,
    ),
    readMerge(runId),
    api.listAttention({ limit: 500 }).catch(() => null),
  ]);
  return {
    run,
    stages,
    // Reopening a pull request can bring back work whose close is on record.
    merge: merge === 'closed' && isLive(run) ? 'not_merged' : merge,
    decisions: queue?.items.filter((item) => item.run_id === runId) ?? [],
    decisionsComplete: queue !== null && !queue.truncated && queue.degraded.length === 0,
  };
}
