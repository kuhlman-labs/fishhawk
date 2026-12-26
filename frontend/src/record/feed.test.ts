import { afterEach, describe, expect, it, vi } from 'vitest';
import { api } from '@/api/client';
import type { AuditEntry, Run } from '@/api/types';
import { findOtherEntry, findRunEntry, PAGE_SIZE, RecordFeed, WorkLookup } from './feed';

const at = (minutesAgo: number) => new Date(Date.UTC(2026, 11, 26, 12) - minutesAgo * 60_000);
const entry = (sequence: number, category = 'x', over: Partial<AuditEntry> = {}): AuditEntry => ({
  id: `id-${sequence}`,
  sequence,
  run_id: 'r1',
  stage_id: null,
  ts: at(1000 - sequence).toISOString(),
  category,
  actor_kind: 'system',
  actor_subject: null,
  payload: {},
  prev_hash: null,
  entry_hash: 'h',
  ...over,
});

/** Serves each category newest first, `size` at a time, as the API does. */
function serve(entries: AuditEntry[], size = 2) {
  const newestFirst = [...entries].sort((a, b) => b.sequence - a.sequence);
  return vi.spyOn(api, 'listGlobalAudit').mockImplementation(async (params) => {
    const all = newestFirst.filter((e) => !params?.category || e.category === params.category);
    const start = Number(params?.cursor ?? 0);
    const end = start + size;
    return { items: all.slice(start, end), next_cursor: end < all.length ? String(end) : null };
  });
}
const sequences = (entries: AuditEntry[]) => entries.map((e) => e.sequence);

afterEach(() => vi.restoreAllMocks());

describe('RecordFeed', () => {
  it('merges categories newest first and says when everything was read', async () => {
    serve([entry(1, 'a'), entry(2, 'b'), entry(3, 'a'), entry(4, 'a'), entry(5, 'b')]);
    const page = await new RecordFeed({ categories: ['a', 'b'] }, '', new WorkLookup()).next();
    expect(sequences(page.entries)).toEqual([5, 4, 3, 2, 1]);
    expect(page).toMatchObject({ done: true, readTo: null, undecided: 0 });
  });

  it('loses and repeats nothing across pages', async () => {
    const all = Array.from({ length: PAGE_SIZE + 15 }, (_, i) => entry(i + 1, i % 3 ? 'a' : 'b'));
    serve(all, 7);
    const feed = new RecordFeed({ categories: ['a', 'b'] }, '', new WorkLookup());
    const first = await feed.next();
    expect(first.entries).toHaveLength(PAGE_SIZE);
    expect(first.done).toBe(false);
    const second = await feed.next();
    expect(sequences([...first.entries, ...second.entries])).toEqual(sequences(all).reverse());
    expect(second.done).toBe(true);
  });

  it('shows an entry once when new ones push it onto the next page', async () => {
    vi.spyOn(api, 'listGlobalAudit')
      .mockResolvedValueOnce({ items: [entry(3), entry(2)], next_cursor: '2' })
      .mockResolvedValueOnce({ items: [entry(2), entry(1)], next_cursor: null });
    const page = await new RecordFeed({ categories: [] }, '', new WorkLookup()).next();
    expect(sequences(page.entries)).toEqual([3, 2, 1]);
  });

  it('stops after a bounded read, and says how far back it looked', async () => {
    serve(Array.from({ length: 200 }, (_, i) => entry(i + 1)));
    const feed = new RecordFeed({ categories: [], keep: () => false }, '', new WorkLookup());
    const page = await feed.next();
    expect(page.entries).toEqual([]);
    expect(page.done).toBe(false);
    // 24 reads of two, down from entry 200.
    expect(page.readTo?.toISOString()).toBe(entry(153).ts);
  });

  it('continues after a failed read without losing what it had', async () => {
    vi.spyOn(api, 'listGlobalAudit')
      .mockResolvedValueOnce({ items: [entry(3)], next_cursor: '1' })
      .mockRejectedValueOnce(new Error('down'))
      .mockResolvedValueOnce({ items: [entry(2)], next_cursor: null });
    const feed = new RecordFeed({ categories: [] }, '', new WorkLookup());
    await expect(feed.next()).rejects.toThrow('down');
    expect(sequences((await feed.next()).entries)).toEqual([3, 2]);
  });

  it('filters by repository and counts entries it could not place', async () => {
    serve([
      entry(1),
      entry(2, 'x', { run_id: 'other' }),
      entry(3, 'x', { run_id: 'hidden' }),
      entry(4, 'x', { run_id: null as never }),
      entry(5, 'x', { run_id: null as never, payload: { repo: 'acme/app' } }),
    ]);
    vi.spyOn(api, 'listRuns').mockRejectedValue(new Error('down'));
    vi.spyOn(api, 'getRun').mockImplementation(async (id) => {
      if (id === 'hidden') throw new Error('403');
      return { id, repo: id === 'r1' ? 'acme/app' : 'acme/other' } as Run;
    });
    const page = await new RecordFeed({ categories: [] }, 'acme/app', new WorkLookup()).next();
    expect(sequences(page.entries)).toEqual([5, 1]);
    expect(page.undecided).toBe(1);
  });
});

describe('finding one entry', () => {
  it('refuses a later entry when the one asked for is missing', async () => {
    const list = vi
      .spyOn(api, 'listRunAudit')
      .mockResolvedValue({ items: [entry(9)], next_cursor: null });
    expect(await findRunEntry('r1', 8)).toBeNull();
    expect(await findRunEntry('r1', 9)).toMatchObject({ sequence: 9 });
    expect(list).toHaveBeenCalledWith('r1', { sinceSequence: 7, limit: 1, category: undefined });
  });

  it('pages through the category of an entry without a run', async () => {
    serve([entry(1), entry(2), entry(3)]);
    expect(await findOtherEntry(1, 'x')).toMatchObject({ sequence: 1 });
    expect(await findOtherEntry(99, 'x')).toBeNull();
  });

  it('says when it stopped before the end', async () => {
    serve(Array.from({ length: 50 }, (_, i) => entry(i + 1)));
    expect(await findOtherEntry(1, 'x')).toBe('not-reached');
  });
});
