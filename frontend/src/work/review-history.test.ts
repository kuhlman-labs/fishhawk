import { afterEach, expect, it, vi } from 'vitest';
import type { GateView } from '@/api/types';
import { gateFixtures, serve } from '@/test-api';
import { readReviewHistory } from './review-history';

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

const history = {
  rounds_status: 'ok',
  verdicts_status: 'ok',
  commits_status: 'ok',
  children_status: 'ok',
  unavailable_sources: [],
  rounds: [],
  unmatched_verdicts: [],
  post_review_commits: [],
  has_children: false,
};
const view = {
  run_id: 'local',
  ...gateFixtures.concerns,
  history_incomplete: false,
  review_history: history,
};

async function read(raw: unknown) {
  const getRunGateView = vi.fn().mockResolvedValue(raw);
  const result = await readReviewHistory('local', { getRunGateView });
  expect(getRunGateView.mock.calls).toEqual([['local']]);
  return result;
}

it('rejects foreign gate evidence', async () => {
  for (const run_id of ['another', undefined, '']) {
    const result = await read({
      ...view,
      run_id,
      review_diff_truncated: {
        ...gateFixtures.cut.review_diff_truncated,
        omitted_files: ['foreign-only.ts'],
      },
    });
    expect(JSON.stringify(result)).not.toContain('foreign-only.ts');
    expect(result.gate).toBeNull();
    expect(result.gaps).toEqual(['review evidence']);
  }
});

it('skips a read without a run ID', async () => {
  const getRunGateView = vi.fn();
  expect((await readReviewHistory('', { getRunGateView })).gaps).toEqual(['the run ID']);
  expect(getRunGateView).not.toHaveBeenCalled();
});

it('reads once through the client, preserving null normalization, empty lists and false', async () => {
  const fetch = serve({ '/v0/runs/local/gate-view': { ...view, suppressed_relitigations: null } });
  const result = await readReviewHistory('local');
  expect(fetch).toHaveBeenCalledTimes(1);
  expect(fetch.mock.calls[0][0]).toBe('/v0/runs/local/gate-view');
  expect(result).toMatchObject({
    gaps: [],
    hasChildren: false,
    rounds: [],
    commits: [],
    unmatched: [],
    gate: { suppressed_relitigations: [] },
  });
});

it.each([null, false, 'bad', [], {}, { run_id: 'local' }])(
  'isolates unreadable data in an invalid envelope %j',
  async (raw) => {
    expect(await read(raw)).toMatchObject({ gate: null, gaps: ['review evidence'] });
  },
);

it('isolates unreadable data in a broken ledger', async () => {
  const result = await read({ ...view, open: 'broken' });
  expect(result.gaps).toEqual(['open concerns']);
  expect(result.gate?.settled).toEqual(view.settled);
  expect(result.hasChildren).toBe(false);
});

it('isolates unreadable data in a malformed list member', async () => {
  const commit = { kind: 'other', sha: 'kept', initial_publication: false, records: [] };
  const result = await read({
    ...view,
    settled: [null, ...view.settled],
    open: [
      {
        ...view.open[0],
        fixups: [null, ...view.open[0].fixups],
        resolutions: [false, ...view.open[0].resolutions],
      },
    ],
    review_history: {
      ...history,
      post_review_commits: [null, commit, { sha: 42 }],
      rounds: [
        null,
        {
          sequence: 12,
          stage_id: 's',
          fixup_only: false,
          reviewed_head: { status: 'head_unknown' },
          verdicts: [{}, { sequence: 20, stage_id: 's', review_round_sequence: 12 }],
        },
      ],
    },
  });
  expect(result.gaps.sort()).toEqual([
    'concern resolutions',
    'fix-up attempts',
    'recorded commits',
    'review starts',
    'review verdicts',
    'settled concerns',
  ]);
  expect(result.gate?.open).toEqual(view.open);
  expect(result.gate?.settled).toEqual(view.settled);
  expect(result.rounds[0]).toMatchObject({ number: 2, verdicts: [{ sequence: 20 }] });
  expect(result.commits).toEqual([commit]);
});

it.each([
  ['missing status', { rounds_status: undefined }, 'review starts'],
  ['null', { rounds: null }, 'review starts'],
  ['ok with absent data', { unmatched_verdicts: undefined }, 'review verdicts'],
  ['missing child probe', { has_children: undefined }, 'child runs'],
  ['wrong child type', { has_children: 0 }, 'child runs'],
  ['null sources', { unavailable_sources: null }, 'history sources'],
  [
    'broken record',
    {
      post_review_commits: [
        { kind: 'fixup', sha: 'fix', initial_publication: false, records: [null] },
      ],
    },
    'recorded commits',
  ],
] as const)('isolates unreadable data with %s', async (_, over, gap) => {
  const result = await read({ ...view, review_history: { ...history, ...over } });
  expect(result.gaps).toEqual([gap]);
  expect(result.gate?.open).toEqual(view.open);
  expect(result.hasChildren).toBe(gap === 'child runs' ? undefined : false);
});

it('isolates unreadable data in optional checks', async () => {
  const result = await read({
    ...view,
    live_validation: { pending_criteria_count: -1 },
    gate_isolation: null,
    diff_secrets_suppressed: { suppressed_hit_count: '0' },
    review_head_mismatch: { pushed_head_sha: {} },
    review_diff_truncated: false,
  });
  expect(result.gaps).toEqual([
    'live checks',
    'gate isolation',
    'the count of suppressed secret matches',
    'reviewed and pushed versions',
    'cut patches',
  ]);
  expect(result.gate?.live_validation).toBeUndefined();
  expect(result.gate?.open).toEqual(view.open);
});

it('keeps exceptions private and bounds the whole read', async () => {
  vi.useFakeTimers();
  const getRunGateView = vi
    .fn<() => Promise<GateView>>()
    .mockRejectedValueOnce(new Error('internal'))
    .mockReturnValueOnce(new Promise(() => {}));
  const failed = await readReviewHistory('local', { getRunGateView });
  expect(failed.gaps).toEqual(['review evidence']);
  expect(JSON.stringify(failed)).not.toContain('internal');
  const pending = readReviewHistory('local', { getRunGateView });
  await vi.advanceTimersByTimeAsync(20000);
  expect(await pending).toEqual(failed);
});
