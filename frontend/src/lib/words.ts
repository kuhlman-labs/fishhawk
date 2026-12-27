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

/** "18 min", "5 h 12 min" or "2 days 3 h", for a length of time in seconds. */
export function durationWords(seconds: number): string {
  const minutes = Math.round(seconds / 60);
  if (minutes < 1) return 'less than a minute';
  if (minutes < 60) return `${minutes} min`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return minutes % 60 ? `${hours} h ${minutes % 60} min` : `${hours} h`;
  const days = Math.floor(hours / 24);
  const whole = days === 1 ? '1 day' : `${days} days`;
  return hours % 24 ? `${whole} ${hours % 24} h` : whole;
}

/** "a", "a and b" or "a, b and c". */
export function listWords(items: readonly string[]): string {
  if (items.length < 2) return items.join('');
  return `${items.slice(0, -1).join(', ')} and ${items[items.length - 1]}`;
}

/** "feature_change" reads as "feature change". */
export function plainId(id: string): string {
  return id.replaceAll('_', ' ');
}

/** Starts a line with a capital: "docs change" reads as "Docs change". */
export function capitalized(text: string): string {
  return text.charAt(0).toUpperCase() + text.slice(1);
}

/** "github:octo" reads as "octo". A name with no sign-in service is unchanged. */
export function personName(subject: string): string {
  return subject.replace(/^(github|gitlab):/, '');
}
