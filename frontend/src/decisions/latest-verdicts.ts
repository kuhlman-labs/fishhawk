import type { AttentionReviewVerdict } from '@/api/types';

/** Verdicts arrive oldest first across every round, so keep each reviewer's last. */
export function latestVerdicts(verdicts: AttentionReviewVerdict[]): AttentionReviewVerdict[] {
  const byReviewer = new Map<string, AttentionReviewVerdict>();
  for (const v of verdicts) byReviewer.set(v.reviewer_model ?? '', v);
  return [...byReviewer.values()];
}
