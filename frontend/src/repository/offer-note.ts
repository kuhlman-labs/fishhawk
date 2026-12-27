import type { CaptainOffer, HandoverBrief } from '@/api/captain';
import type { AsyncState } from '@/api/use-async';

/*
 * Whether the summary is the one recorded with the offer. An offer recorded
 * without one is checked first, so it can't look as if it had matched.
 */
export function offerBriefNote(offer: CaptainOffer, state: AsyncState<HandoverBrief>): string {
  if (offer.brief_unavailable) {
    return "Fishhawk couldn't record a summary when this was offered. The one below is from now.";
  }
  if (!offer.brief_hash) {
    return 'This offer has no recorded summary. The one below is from now.';
  }
  if (state.status !== 'ok') {
    return "Fishhawk can't say whether anything changed since the offer.";
  }
  return state.data.brief_hash === offer.brief_hash
    ? 'The summary below is the same as when this was offered.'
    : 'Things have changed since this was offered. The summary below is from now.';
}
