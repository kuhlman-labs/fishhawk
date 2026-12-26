export function workPath(runId: string): string {
  return `/runs/${encodeURIComponent(runId)}`;
}

export function evidencePath(runId: string): string {
  return `${workPath(runId)}/evidence`;
}

export function stagePath(runId: string, stageId: string): string {
  return `${workPath(runId)}/stages/${encodeURIComponent(stageId)}`;
}

/** One entry in the record. */
export function entryPath(runId: string, sequence: number): string {
  return `/record/runs/${encodeURIComponent(runId)}/${sequence}`;
}

export function campaignPath(campaignId: string): string {
  return `/campaigns/${encodeURIComponent(campaignId)}`;
}
