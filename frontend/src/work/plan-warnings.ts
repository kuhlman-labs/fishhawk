import { api } from '@/api/client';
import { useAsync } from '@/api/use-async';
import { TIMEOUT_MS } from '@/api/use-live';

export interface PlanWarnings {
  warnings: string[];
  incomplete: boolean;
}

const gap: PlanWarnings = { warnings: [], incomplete: true };

function readable(value: unknown): value is string {
  return typeof value === 'string' && value.trim() !== '';
}

function decode(payload: unknown): PlanWarnings {
  if (
    !payload ||
    typeof payload !== 'object' ||
    !('warnings' in payload) ||
    !Array.isArray(payload.warnings)
  )
    return gap;
  const warnings: string[] = [];
  let incomplete = false;
  for (const member of payload.warnings) {
    if (readable(member)) warnings.push(member);
    else {
      incomplete = true;
      if (member && typeof member === 'object' && readable(member.text)) warnings.push(member.text);
    }
  }
  return { warnings, incomplete };
}

/** A stage advisory has no artifact ID. Only a complete scan can identify its newest entry. */
export async function loadPlanWarnings(runId: string, stageId: string): Promise<PlanWarnings> {
  let timer: ReturnType<typeof setTimeout>;
  const deadline = new Promise<null>((resolve) => {
    timer = setTimeout(() => resolve(null), TIMEOUT_MS);
  });
  let cursor: string | undefined;
  let highest = 0;
  let warnings: string[] = [];
  let incomplete = false;
  try {
    for (let page = 0; page < 10; page++) {
      const result = await Promise.race([
        deadline,
        api.listRunAudit(runId, { stageId, category: 'plan_warnings', limit: 500, cursor }),
      ]);
      if (!result || !Array.isArray(result.items)) return gap;
      for (const row of result.items) {
        if (!row || !readable(row.stage_id) || !readable(row.category) || !readable(row.run_id))
          return gap;
        if (row.stage_id !== stageId || row.run_id !== runId || row.category !== 'plan_warnings')
          continue;
        if (!Number.isSafeInteger(row.sequence) || row.sequence < 1) return gap;
        const decoded = decode(row.payload);
        incomplete ||= decoded.incomplete;
        if (row.sequence > highest) {
          highest = row.sequence;
          warnings = decoded.warnings;
        } else if (row.sequence === highest) {
          warnings = [];
          incomplete = true;
        }
      }
      const next = result.next_cursor;
      if (next == null || next === '') {
        return { warnings, incomplete };
      }
      if (!readable(next)) return gap;
      cursor = next;
    }
    return gap;
  } catch {
    return gap;
  } finally {
    clearTimeout(timer!);
  }
}

export function usePlanWarnings(runId: string, stageId: string, artifactId: string) {
  return useAsync(() => loadPlanWarnings(runId, stageId), [runId, stageId, artifactId]);
}
