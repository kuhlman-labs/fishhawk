import { shortTime } from '@/lib/words';

/** "Today", "Yesterday", "Monday, December 22". Days are the reader's own. */
export function dayName(iso: string, now: Date = new Date()): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return 'Unknown date';
  if (date.toDateString() === now.toDateString()) return 'Today';
  const yesterday = new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1);
  if (date.toDateString() === yesterday.toDateString()) return 'Yesterday';
  return date.toLocaleDateString(undefined, {
    weekday: 'long',
    month: 'long',
    day: 'numeric',
    year: date.getFullYear() === now.getFullYear() ? undefined : 'numeric',
  });
}

/** "2:41 PM", for a row under its day. */
export function clockTime(iso: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return 'Unknown time';
  return date.toLocaleTimeString(undefined, { hour: 'numeric', minute: '2-digit' });
}

/** "December 24, 2026 at 2:41:07 PM PST". */
export function exactTime(iso: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return 'Unknown time';
  return date.toLocaleString(undefined, { dateStyle: 'long', timeStyle: 'long' });
}

/** "2:41 PM" today, "Dec 3, 2:41 PM" before. */
export function dayAndTime(date: Date, now: Date = new Date()): string {
  const day = shortTime(date, now);
  return date.toDateString() === now.toDateString()
    ? day
    : `${day}, ${clockTime(date.toISOString())}`;
}

/** "PST", or null when the browser has no short name for it. */
export function zoneName(date: Date = new Date()): string | null {
  const parts = new Intl.DateTimeFormat(undefined, { timeZoneName: 'short' }).formatToParts(date);
  return parts.find((part) => part.type === 'timeZoneName')?.value ?? null;
}
