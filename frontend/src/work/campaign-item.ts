import type { CampaignItem, CampaignItemAwaitingHostDispatcher } from '@/api/types';
import { stateLabel, type StateLabel } from '@/lib/state-labels';
import { shortTime } from '@/lib/words';

export function issueName(ref: string): string {
  const number = ref.match(/^issue:(\d+)$/)?.[1];
  return number ? `Issue #${number}` : ref;
}

export function itemState(item: CampaignItem): StateLabel {
  if (item.state === 'paused' || item.awaiting?.kind === 'human') {
    return stateLabel('awaiting_human');
  }
  if (item.state === 'running') return stateLabel('running', item.awaiting?.stage_type);
  return stateLabel(item.state);
}

/** What holds up a piece of work, when something does. */
export function itemFact(item: CampaignItem): string | null {
  const parts: string[] = [];
  if (item.state === 'pending' || item.state === 'blocked') {
    if (item.depends_on.length > 0) {
      parts.push(`After ${item.depends_on.map(issueName).join(', ')}`);
    }
  }
  const starter = item.awaiting?.host_dispatcher;
  if (starter && starter.state !== 'live') parts.push(starterProblem(starter));
  else if (item.awaiting?.kind === 'host_dispatcher') parts.push('Waiting for an agent to start');
  return parts.length > 0 ? parts.join('. ') : null;
}

/** Why the machine that starts agents isn't starting this one. */
export function starterProblem(s: CampaignItemAwaitingHostDispatcher): string {
  const host = s.host ? ` on ${s.host}` : '';
  switch (s.state) {
    case 'live':
      return 'Waiting for an agent to start';
    case 'waiting':
    case 'in_flight':
      return `Waiting its turn to start${host}`;
    case 'held':
      return `Starting agents${host} is on hold`;
    case 'paused':
      return `Starting agents${host} is paused`;
    case 'capped':
      return `Today's limit for starting agents${host} is reached${
        s.cap_resets_at ? `. It resets ${shortTime(s.cap_resets_at)}` : ''
      }`;
    case 'stale':
      return `The program that starts agents${host} has stopped reporting${
        s.last_heartbeat_at ? `. Its last report was ${shortTime(s.last_heartbeat_at)}` : ''
      }`;
    case 'absent':
      return 'No program is set up to start agents';
    case 'refusing': {
      const code = s.refusal_code ?? s.tick_failure_code;
      return `Fishhawk can't start an agent${host}${code ? ` (${code})` : ''}`;
    }
    default:
      return `Waiting for an agent to start, for a reason this page doesn't know (${String(s.state)})`;
  }
}
