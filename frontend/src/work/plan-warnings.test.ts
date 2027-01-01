import { afterEach, describe, expect, it, vi } from 'vitest';
import { api } from '@/api/client';
import { TIMEOUT_MS } from '@/api/use-live';
import { loadPlanWarnings } from './plan-warnings';

const row = (sequence: number, warnings: unknown, over = {}) => ({
  run_id: 'r',
  stage_id: 's',
  category: 'plan_warnings',
  sequence,
  payload: { warnings },
  ...over,
});
const older = row(1, ['Older']);
const gap = { incomplete: true, warnings: [] };
const read = () => loadPlanWarnings('r', 's');
function pages(...values: unknown[]) {
  const fetch = vi.spyOn(api, 'listRunAudit').mockResolvedValue({ items: [], next_cursor: null });
  for (const value of values) fetch.mockResolvedValueOnce(value as never);
  return fetch;
}
afterEach(() => {
  vi.restoreAllMocks();
  vi.useRealTimers();
});

describe('latest recorded warnings', () => {
  it.each(['', null, undefined])(
    'uses the greatest matching sequence across pages ending with %j',
    async (end) => {
      const warnings = [' new: <raw> ', 'repeat', 'repeat'];
      const fetch = pages(
        { items: [older, row(8, warnings)], next_cursor: 'x +/= ?' },
        {
          items: [
            row(3, ['Other']),
            row(9, ['wrong stage'], { stage_id: 'q' }),
            row(10, ['wrong category'], { category: 'q' }),
            row(11, ['wrong run'], { run_id: 'q' }),
          ],
          ...(end === undefined ? {} : { next_cursor: end }),
        },
      );
      expect(await read()).toEqual({ warnings, incomplete: false });
      const filters = { stageId: 's', category: 'plan_warnings', limit: 500 };
      expect(fetch.mock.calls).toEqual([
        ['r', { ...filters, cursor: undefined }],
        ['r', { ...filters, cursor: 'x +/= ?' }],
      ]);
    },
  );
  it('uses the newest matching entry on the second page', async () => {
    pages(
      { items: [older], next_cursor: 'next' },
      { items: [row(3, ['Newest']), row(2, ['Middle'])] },
    );
    expect(await read()).toEqual({ warnings: ['Newest'], incomplete: false });
  });
  it('accepts no entries and clears the deadline', async () => {
    vi.useFakeTimers();
    pages({ items: [] });
    expect(await read()).toEqual({ incomplete: false, warnings: [] });
    expect(vi.getTimerCount()).toBe(0);
  });
});

describe('Warning gaps', () => {
  it.each([0, 1])('drops earlier rows on a request failure after %i pages', async (count) => {
    const fetch = pages(...(count ? [{ items: [older], next_cursor: 'next' }] : []));
    fetch.mockRejectedValueOnce(new Error('offline'));
    expect(await read()).toEqual(gap);
    expect(fetch).toHaveBeenCalledTimes(count + 1);
  });
  it('uses one deadline across pages and stops on a late response', async () => {
    vi.useFakeTimers();
    const fetch = pages()
      .mockImplementationOnce(
        () =>
          new Promise((resolve) =>
            setTimeout(() => resolve({ items: [], next_cursor: 'more' }), TIMEOUT_MS - 1),
          ),
      )
      .mockImplementationOnce(
        () =>
          new Promise((resolve) =>
            setTimeout(() => resolve({ items: [], next_cursor: 'late' }), 10),
          ),
      );
    const result = read();
    await vi.advanceTimersByTimeAsync(TIMEOUT_MS);
    expect(await result).toEqual(gap);
    await vi.advanceTimersByTimeAsync(10);
    expect(fetch).toHaveBeenCalledTimes(2);
  });
  it('stops at ten pages even if the eleventh would complete', async () => {
    const fetch = pages(
      ...Array.from({ length: 10 }, (_, i) => ({
        items: [row(i + 1, ['old'])],
        next_cursor: String(i),
      })),
      { items: [row(99, ['late'])] },
    );
    expect(await read()).toEqual(gap);
    expect(fetch).toHaveBeenCalledTimes(10);
  });
  it.each([
    null,
    {},
    { items: null },
    { items: 3 },
    { items: [older], next_cursor: 3 },
    { items: [older], next_cursor: '  ' },
  ])('rejects an incomplete envelope %j', async (value) => {
    const fetch = pages(value);
    expect(await read()).toEqual(gap);
    expect(fetch).toHaveBeenCalledTimes(1);
  });
  it.each([
    null,
    {},
    ...[
      { stage_id: null },
      { category: '' },
      { run_id: 1 },
      { sequence: 0 },
      { sequence: 2.5 },
      { sequence: '3' },
      { sequence: 1 },
      { payload: null },
      { payload: undefined },
      { payload: {} },
      { payload: { warnings: 'oops' } },
    ].map((over) => row(2, ['bad'], over)),
  ])('does not fall back to an older entry for %j', async (value) => {
    pages({ items: [older, value] });
    expect(await read()).toEqual(gap);
  });
  it.each([
    [' ', []],
    [3, []],
    [null, []],
    [{}, []],
    [{ text: 'new format' }, ['new format']],
    [{ text: ' ' }, []],
  ] as const)('keeps readable siblings beside %j', async (value, retained) => {
    pages({ items: [older, row(4, ['first', value, 'last'])] });
    expect(await read()).toEqual({ incomplete: true, warnings: ['first', ...retained, 'last'] });
  });
  it('reports a malformed older payload without losing a readable newest one', async () => {
    pages({ items: [row(1, null), row(3, ['current'])] });
    expect(await read()).toEqual({ incomplete: true, warnings: ['current'] });
  });
});
