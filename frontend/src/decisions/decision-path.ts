export function decisionPath(itemId: string): string {
  return `/decisions/${encodeURIComponent(itemId)}`;
}

/** Router state carried back to the queue, which shows it as a confirmation. */
export interface DecidedState {
  decided: string;
}
