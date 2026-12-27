import type { WorkItem } from '@/api/types';
import { stateLabel, type StateLabel } from '@/lib/state-labels';
import { countWord, countWordCap, waitedFor } from '@/lib/words';

export function workStateLabel(item: WorkItem): StateLabel {
  switch (item.state) {
    case 'not_started':
      return stateLabel('pending');
    case 'starting':
      return stateLabel('dispatched');
    case 'moving':
      return stateLabel('running', item.step);
    case 'waiting':
      return { label: 'Waiting', tone: 'muted' };
    case 'needs_person':
      return stateLabel('awaiting_approval');
    case 'quiet': {
      const quiet = waitedFor(item.last_report_at ?? item.state_since);
      return { label: quiet ? `Quiet for ${quiet}` : 'Quiet', tone: 'warning', mark: '!' };
    }
    case 'failed':
      return stateLabel('failed');
    default:
      return stateLabel('unknown');
  }
}

/** "Three moving, one quiet, one failed": anything not known to move is apart. */
export function movingTitle(items: WorkItem[]): string {
  const count = (...states: WorkItem['state'][]) =>
    items.filter((i) => states.includes(i.state)).length;
  const moving = count('moving', 'starting');
  const parts: [number, string][] = [
    [count('waiting', 'not_started'), 'waiting'],
    [count('needs_person'), 'waiting for a person'],
    [count('quiet'), 'quiet'],
    [count('failed'), 'failed'],
  ];
  const known = parts.reduce((sum, [n]) => sum + n, moving);
  parts.push([items.length - known, 'in an unknown state']);
  const rest = parts.filter(([n]) => n > 0).map(([n, label]) => `${countWord(n)} ${label}`);
  return [`${countWordCap(moving)} moving`, ...rest].join(', ');
}
