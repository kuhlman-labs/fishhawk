import type {
  DelegationConfirmationResponse,
  DelegationWorkflowStatus,
  RepoDelegation,
} from '@/api/captain';
import type { AsyncState } from '@/api/use-async';
import type { StateLabel } from '@/lib/state-labels';
import { personName } from '@/lib/words';
import { errorCode } from './error-code';

/*
 * Whether the captain has confirmed the limits. An empty list means "all
 * confirmed" only when the server says it could read the confirmations, so
 * every other case is its own answer.
 */
export type Confirmations =
  | { kind: 'loading' }
  | { kind: 'unsupported' }
  | { kind: 'unknown'; why: string }
  | { kind: 'known'; data: DelegationConfirmationResponse };

export function readConfirmations(
  view: RepoDelegation,
  verdicts: AsyncState<DelegationConfirmationResponse>,
): Confirmations {
  if (
    verdicts.status === 'error' &&
    errorCode(verdicts.error) === 'delegation_confirm_unconfigured'
  ) {
    return { kind: 'unsupported' };
  }
  if (!view.confirmation) return { kind: 'unknown', why: 'the server left it out' };
  if (view.confirmation.unavailable) return { kind: 'unknown', why: view.confirmation.unavailable };
  if (verdicts.status === 'loading') return { kind: 'loading' };
  if (verdicts.status === 'error') return { kind: 'unknown', why: verdicts.error.message };
  return { kind: 'known', data: verdicts.data };
}

export function statusFor(
  view: RepoDelegation,
  confirmations: Confirmations,
  workflow: string,
): DelegationWorkflowStatus | undefined {
  if (confirmations.kind !== 'known') return undefined;
  return (
    confirmations.data.workflows.find((w) => w.workflow === workflow) ??
    view.workflows.find((w) => w.id === workflow)?.confirmation
  );
}

export function statusLabel(
  confirmations: Confirmations,
  status: DelegationWorkflowStatus | undefined,
): StateLabel {
  if (confirmations.kind === 'loading') return { label: 'Checking', tone: 'muted' };
  if (status?.status === 'confirmed') return { label: 'Confirmed', tone: 'muted' };
  if (status?.status === 'no_captain') return { label: 'No captain', tone: 'muted' };
  if (status?.status === 'unconfirmed')
    return { label: 'Not confirmed', tone: 'warning', mark: '!' };
  return { label: 'Unknown', tone: 'warning', mark: '!' };
}

export function statusSentence(status: DelegationWorkflowStatus | undefined): string {
  switch (status?.status) {
    case 'confirmed':
      return status.confirmation
        ? `${personName(status.confirmation.subject)} confirmed these limits.`
        : 'The captain confirmed these limits.';
    case 'no_captain':
      return 'There has never been a captain here, so nobody has confirmed these limits.';
    case 'unconfirmed':
      if (status.reason === 'handover') {
        return 'The captain changed, and the new one has not confirmed these limits.';
      }
      if (status.reason === 'hash_stale') return 'These limits changed after they were confirmed.';
      return 'The captain has not confirmed these limits.';
    default:
      return "Fishhawk didn't say whether these limits are confirmed.";
  }
}

export const UNSUPPORTED =
  "This Fishhawk server doesn't keep confirmations, so limits can't be confirmed or lowered here.";
