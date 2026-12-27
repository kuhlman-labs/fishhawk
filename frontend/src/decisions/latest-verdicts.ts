import type { AttentionReviewVerdict } from '@/api/types';

/** Verdicts arrive oldest first across every round, so keep each reviewer's last.
 * Two reviewers can share a model and differ only by persona. */
export function latestVerdicts(verdicts: AttentionReviewVerdict[]): AttentionReviewVerdict[] {
  const byReviewer = new Map<string, AttentionReviewVerdict>();
  for (const v of verdicts) byReviewer.set(JSON.stringify([v.reviewer_model, v.persona]), v);
  return [...byReviewer.values()];
}

export function verdictText(v: AttentionReviewVerdict): string {
  const who = [v.reviewer_model || 'A reviewer', v.persona && `(${v.persona})`]
    .filter(Boolean)
    .join(' ');
  const concerns = `${v.concern_count} concern${v.concern_count === 1 ? '' : 's'}`;
  if (v.verdict === 'reject') return `${who} rejected it with ${concerns}.`;
  if (v.verdict === 'approve' || v.verdict === 'approve_with_concerns') {
    return `${who} approved it${v.concern_count > 0 ? ` with ${concerns}` : ''}.`;
  }
  return `${who} answered "${v.verdict}" with ${concerns}.`;
}
