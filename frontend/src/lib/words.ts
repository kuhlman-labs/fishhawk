const WORDS = ['no', 'one', 'two', 'three', 'four', 'five', 'six', 'seven', 'eight', 'nine'];

/** Counts up to nine as words, for titles and sentences. */
export function countWord(n: number): string {
  return WORDS[n] ?? String(n);
}

/** "20 min", "2 h" or "3 days"; null when the time can't be read. */
export function waitedFor(iso: string | undefined, now: number = Date.now()): string | null {
  if (!iso) return null;
  const then = new Date(iso).getTime();
  if (Number.isNaN(then)) return null;
  const minutes = Math.max(0, Math.floor((now - then) / 60_000));
  if (minutes < 1) return 'less than a minute';
  if (minutes < 60) return `${minutes} min`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return `${hours} h`;
  const days = Math.floor(hours / 24);
  return days === 1 ? '1 day' : `${days} days`;
}

/** Counts up to nine as words, to start a sentence. */
export function countWordCap(n: number): string {
  const word = countWord(n);
  return word[0].toUpperCase() + word.slice(1);
}

/** "2:41 pm" today, "Dec 24" this year, "Dec 24, 2025" before that. */
export function shortTime(iso: string | Date, now: Date = new Date()): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return 'Unknown time';
  if (date.toDateString() === now.toDateString()) {
    return date.toLocaleTimeString(undefined, { hour: 'numeric', minute: '2-digit' });
  }
  return date.toLocaleDateString(undefined, {
    month: 'short',
    day: 'numeric',
    year: date.getFullYear() === now.getFullYear() ? undefined : 'numeric',
  });
}

/** What a person calls a run: its issue title, else its trigger, else its date. */
export function workName(run: {
  issue_context?: { title: string };
  trigger_ref?: string | null;
  created_at: string;
}): string {
  const title = run.issue_context?.title?.trim();
  if (title) return title;
  const issue = run.trigger_ref?.match(/^issue:(\d+)$/)?.[1];
  if (issue) return `Issue #${issue}`;
  return run.trigger_ref || `Work started ${shortTime(run.created_at)}`;
}

/** "issue:42" and "#42" both read as "Epic #42". */
export function epicName(ref: string): string {
  const number = ref.match(/(\d+)$/)?.[1];
  return number ? `Epic #${number}` : ref;
}
