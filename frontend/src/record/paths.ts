import type { AuditEntry } from '@/api/types';

const withQuery = (path: string, query: Record<string, string | undefined>) => {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(query)) if (value) params.set(key, value);
  return params.size > 0 ? `${path}?${params}` : path;
};

/** The record, for one repository when `repo` is given. */
export const recordPath = (repo?: string) => withQuery('/record', { repo });

export const recordExportPath = (repo?: string) => withQuery('/record/export', { repo });

// The server returns these only to a request that names the category.
const NEEDS_CATEGORY = 'delegation_shadow_evaluated';

/*
 * One entry. An entry without a run has no address in the API, so its page
 * looks through its category to find it.
 */
export function entryPath(
  entry: Pick<AuditEntry, 'sequence' | 'category'> & { run_id: string | null },
): string {
  const { run_id: runId, sequence, category } = entry;
  if (!runId) return withQuery(`/record/entries/${sequence}`, { category });
  return withQuery(`/record/runs/${encodeURIComponent(runId)}/${sequence}`, {
    category: category === NEEDS_CATEGORY ? category : undefined,
  });
}
