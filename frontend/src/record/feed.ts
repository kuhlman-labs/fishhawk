import { api } from '@/api/client';
import type { AuditEntry, Run } from '@/api/types';
import { workName } from '@/lib/words';
import type { RecordFilter } from './filters';
import { payloadOf } from './sentences';

/*
 * Reads the record newest first. The API filters by one category at a time and
 * not by repository, so a filter with several categories reads one list for
 * each and merges them, and a repository filter looks up the repository of
 * every entry's run. An entry is shown only once every list has been read back to
 * its time, so nothing is missing between two entries on the page.
 */

const READ_SIZE = 100;
export const PAGE_SIZE = 40;
// How much one press of "Show earlier entries" may read.
const MAX_READS = 24;
const RECENT_RUNS = 100;

interface Source {
  category?: string;
  cursor?: string;
  done: boolean;
  waiting: AuditEntry[];
  /** The time of the last entry read, whether or not it matched. */
  readTo: number;
}

export interface FeedPage {
  entries: AuditEntry[];
  /** True when every matching entry has been read. */
  done: boolean;
  /** How far back the read got, when it stopped before `done`. */
  readTo: Date | null;
  /** Entries left out because their repository couldn't be looked up. */
  undecided: number;
}

const time = (entry: AuditEntry) => {
  const ms = Date.parse(entry.ts);
  // An unreadable time sorts first, so the entry shows instead of blocking the rest.
  return Number.isNaN(ms) ? Infinity : ms;
};

/** Runs and stage types, each looked up once. */
export class WorkLookup {
  private runs = new Map<string, Promise<Run | null>>();
  private stages = new Map<string, Promise<string | undefined>>();

  private recent?: Promise<Run[]>;

  /** The most recent runs, with one request. Empty when they can't be read. */
  readRecent(): Promise<Run[]> {
    this.recent ??= api.listRuns({ limit: RECENT_RUNS }).then(
      ({ items }) => items,
      () => [],
    );
    return this.recent;
  }

  /** Null when the run can't be read. */
  run(id: string): Promise<Run | null> {
    let found = this.runs.get(id);
    if (!found) {
      found = this.readRecent()
        .then((recent) => recent.find((run) => run.id === id) ?? api.getRun(id))
        .catch(() => {
          this.runs.delete(id); // The next page may try again.
          return null;
        });
      this.runs.set(id, found);
    }
    return found;
  }

  async name(id: string): Promise<string | undefined> {
    const run = await this.run(id);
    return run ? workName(run) : undefined;
  }

  stageType(id: string): Promise<string | undefined> {
    let found = this.stages.get(id);
    if (!found) {
      found = api.getStage(id).then(
        (stage) => stage.type,
        () => {
          this.stages.delete(id);
          return undefined;
        },
      );
      this.stages.set(id, found);
    }
    return found;
  }
}

export class RecordFeed {
  private readonly sources: Source[];
  private readonly seen = new Set<string>();
  private ready: AuditEntry[] = [];
  private undecided = 0;
  private readonly filter: RecordFilter;
  private readonly repo: string;
  private readonly work: WorkLookup;

  constructor(filter: RecordFilter, repo: string, work: WorkLookup) {
    this.filter = filter;
    this.repo = repo;
    this.work = work;
    const categories = filter.categories.length > 0 ? filter.categories : [undefined];
    this.sources = categories.map((category) => ({
      category,
      done: false,
      waiting: [],
      readTo: Infinity,
    }));
  }

  /** After a failure, calling this again continues without losing entries. */
  async next(): Promise<FeedPage> {
    for (let reads = 0; ;) {
      this.merge();
      if (this.ready.length >= PAGE_SIZE) break;
      const empty = this.sources.filter((s) => !s.done && s.waiting.length === 0);
      if (empty.length === 0 || reads >= MAX_READS) break;
      reads += empty.length;
      const results = await Promise.allSettled(empty.map((s) => this.read(s)));
      const failure = results.find((r) => r.status === 'rejected');
      if (failure) throw failure.reason;
    }
    const entries = this.ready;
    this.ready = [];
    const undecided = this.undecided;
    this.undecided = 0;
    const done = this.sources.every((s) => s.done && s.waiting.length === 0);
    const readTo = this.horizon();
    return { entries, done, readTo: Number.isFinite(readTo) ? new Date(readTo) : null, undecided };
  }

  /** The time an unread entry could still have: the newest across lists that ran out. */
  private horizon(): number {
    const ranOut = this.sources.filter((s) => !s.done && s.waiting.length === 0);
    return Math.max(...ranOut.map((s) => s.readTo)); // -Infinity when none did
  }

  /** Moves entries to `ready`, newest first, while no unread one could come before. */
  private merge() {
    while (this.ready.length < PAGE_SIZE) {
      let newest: Source | null = null;
      for (const source of this.sources) {
        if (source.waiting.length === 0) continue;
        if (!newest || time(source.waiting[0]) > time(newest.waiting[0])) newest = source;
      }
      if (!newest || time(newest.waiting[0]) <= this.horizon()) return;
      this.ready.push(newest.waiting.shift()!);
    }
  }

  private async read(source: Source) {
    const page = await api.listGlobalAudit({
      limit: READ_SIZE,
      cursor: source.cursor,
      category: source.category,
    });
    const matches = await Promise.all(page.items.map((entry) => this.matches(entry)));
    page.items.forEach((entry, i) => {
      // New entries push old ones onto the next page, so one can arrive twice.
      if (this.seen.has(entry.id)) return;
      this.seen.add(entry.id);
      if (matches[i] === null) this.undecided++;
      else if (matches[i]) source.waiting.push(entry);
    });
    const last = page.items.at(-1);
    if (last) source.readTo = time(last);
    source.done = !page.next_cursor;
    source.cursor = page.next_cursor ?? undefined;
  }

  /** Null when the entry's repository can't be looked up. */
  private async matches(entry: AuditEntry): Promise<boolean | null> {
    if (this.filter.keep && !this.filter.keep(entry)) return false;
    if (!this.repo) return true;
    if (!entry.run_id) {
      const payload = payloadOf(entry);
      return payload.repo === this.repo || payload.repository === this.repo;
    }
    const run = await this.work.run(entry.run_id);
    return run ? run.repo === this.repo : null;
  }
}

/** One entry, or null when the record has none with this address. */
export async function findRunEntry(
  runId: string,
  sequence: number,
  category?: string,
): Promise<AuditEntry | null> {
  const { items } = await api.listRunAudit(runId, {
    sinceSequence: sequence - 1,
    limit: 1,
    category,
  });
  // The server returns the first entry after the anchor, which may be a later one.
  return items[0]?.sequence === sequence ? items[0] : null;
}

const SEARCH_SIZE = 500;
const SEARCH_PAGES = 10;

/**
 * Looks for an entry that belongs to no run. There is no read for one, so this
 * pages through its category. `'not-reached'` means older entries weren't read.
 */
export async function findOtherEntry(
  sequence: number,
  category: string,
): Promise<AuditEntry | null | 'not-reached'> {
  let cursor: string | undefined;
  for (let i = 0; i < SEARCH_PAGES; i++) {
    const page = await api.listGlobalAudit({ category, limit: SEARCH_SIZE, cursor });
    const found = page.items.find((entry) => entry.sequence === sequence);
    if (found) return found;
    if (!page.next_cursor) return null;
    cursor = page.next_cursor;
  }
  return 'not-reached';
}
