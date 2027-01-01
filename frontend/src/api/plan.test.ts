import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { serve } from '@/test-api';
import { loadPlan, readPlan, selectPlan } from './plan';
import type { Artifact } from './types';

const file = { operation: 'modify', path: 'work.go' };
const step = { step: 1, description: 'Add a queue.' };
const check = { id: 'c1', statement: 'Queues the item.' };
const verification = { test_strategy: 'Test concurrency.', rollback_plan: 'Revert.' };
const plan = {
  plan_version: 'standard_v1',
  summary: 'Queue work.',
  scope: { files: [file] },
  approach: [step],
  verification,
};
const artifact = (id: string, time: string, over = {}): Artifact => ({
  id,
  stage_id: 's',
  kind: 'plan',
  schema_version: 'standard_v1',
  content_hash: 'h',
  created_at: '2026-12-01T00:00:' + time,
  content: { ...plan, summary: id },
  ...over,
});
beforeEach(() => vi.stubEnv('TZ', 'UTC'));
afterEach(() => {
  vi.unstubAllEnvs();
  vi.unstubAllGlobals();
});

describe('selects the bound plan', () => {
  it.each([
    ['00Z', '00.12Z'],
    ['00.12Z', '00.120001Z'],
    ['00.120001Z', '00.120001001Z'],
    ['00.99Z', '01Z'],
    ['00.120Z', '00.120001+00:00'],
  ])('orders %s before %s', (a, b) => {
    const current = artifact('current', b);
    const rows = [
      artifact('old', a),
      artifact('other', '04Z', { stage_id: 'other' }),
      current,
      artifact('report', '03Z', { kind: 'pull_request' }),
      artifact('future', '02Z', { schema_version: 'v2' }),
      artifact('last', a),
    ];
    expect(selectPlan(rows, 's', 'decision')).toEqual({ status: 'selected', artifact: current });
    expect(selectPlan(rows, 's', 'step').status).toBe('unsupported');
  });
  it('keeps the first of two identical timestamps', () => {
    const first = artifact('first', '00Z');
    expect(selectPlan([first, artifact('later', '00Z')], 's', 'decision')).toEqual({
      status: 'selected',
      artifact: first,
    });
  });
  it('takes the first exact tie, including equivalent fractional spellings', () => {
    const first = artifact('first', '00.12Z');
    expect(selectPlan([first, artifact('later', '00.120000Z')], 's', 'decision')).toEqual({
      status: 'selected',
      artifact: first,
    });
  });
});

describe('Unreadable plan', () => {
  it.each([
    { id: undefined },
    { id: ' ' },
    { created_at: 'yesterday' },
    { created_at: 'badT00:00:00Z' },
  ])('never substitutes an older plan for %j', (over) => {
    expect(
      selectPlan([artifact('old', '00Z'), artifact('new', '01Z', over)], 's', 'decision').status,
    ).toBe('unreadable');
  });
  it('rejects a malformed list', () =>
    expect(selectPlan(null as never, 's', 'decision').status).toBe('unreadable'));
  const selected = artifact('actual', '01Z', { content: undefined });
  it.each([
    { id: 'wrong' },
    { stage_id: 'wrong' },
    { kind: 'deployment' },
    { schema_version: 'v2' },
    { content: null },
  ])('refuses detail %j', async (over) => {
    serve({ '/v0/artifacts/actual': artifact('actual', '01Z', over) });
    expect(await loadPlan(selected)).toBeNull();
  });
  it('propagates the failed read', async () => {
    serve({ '/v0/artifacts/actual': 500 });
    await expect(loadPlan(selected)).rejects.toThrow();
  });
  it('never fetches a replacement for inline null', async () => {
    const fetchMock = serve({ '/v0/artifacts/actual': artifact('actual', '01Z') });
    expect(await loadPlan({ ...selected, content: null })).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });
  it.each([null, [], {}, { plan_version: 'v2' }])('rejects %j', (value) =>
    expect(readPlan(value)).toBeNull(),
  );
  it.each([
    ['summary', { summary: ' ' }],
    ['files', { scope: null }],
    ['files', { scope: { files: [] } }],
    ['files', { scope: { files: [file, null] } }],
    ['files', { scope: { files: [{ ...file, operation: 'rename' }] } }],
    ['files', { scope: { files: [{ ...file, path: '' }] } }],
    ['line estimate', { scope: { files: [file], estimated_lines_changed: -1 } }],
    ['steps', { approach: [] }],
    ['steps', { approach: [step, null] }],
    ['steps', { approach: [{ ...step, step: 0 }] }],
    ['steps', { approach: [{ ...step, description: 1 }] }],
    ['risks', { risks_and_assumptions: null }],
    ['risks', { risks_and_assumptions: ['ok', false] }],
    ['verification', { verification: null }],
    ['tests', { verification: { ...verification, test_strategy: [] } }],
    ['rollback', { verification: { ...verification, rollback_plan: '' } }],
  ] as const)('names %s for %j', (gap, over) => {
    const read = readPlan({ ...plan, ...over })!;
    expect(read.gaps.has(gap)).toBe(true);
    expect(read.canAnswer).toBe(false);
  });
  it('accepts a zero line estimate and empty risks', () => {
    expect(
      readPlan({
        ...plan,
        scope: { files: [file], estimated_lines_changed: 0 },
        risks_and_assumptions: [],
      }),
    ).toMatchObject({ canAnswer: true, lines: 0, risks: [] });
  });
  it('treats a blank atomicity basis as absent', () => {
    const read = readPlan({ ...plan, irreducible: { rationale: 'Atomic.', atomicity_basis: '' } })!;
    expect(read.irreducible?.basis).toBeUndefined();
    expect(read.gaps.size).toBe(0);
    expect(read.canAnswer).toBe(true);
  });
  it('displays the atomicity basis it checked', () => {
    const basis = vi.fn().mockReturnValueOnce('One build.').mockReturnValue('Second read.');
    const irreducible = {
      rationale: 'Atomic.',
      get atomicity_basis() {
        return basis();
      },
    };
    expect(readPlan({ ...plan, irreducible })?.irreducible?.basis).toBe('One build.');
  });
  it.each([
    ['risks', { risks_and_assumptions: [' ', 'Slow.'] }, 'Slow.'],
    ['exclusions', { verification: { ...verification, out_of_scope: ['Later.', '\t'] } }, 'Later.'],
  ] as const)('omits blank %s without a gap', (field, over, kept) => {
    const read = readPlan({ ...plan, ...over })!;
    expect(read[field]).toEqual([kept]);
    expect(read.gaps.size).toBe(0);
    expect(read.canAnswer).toBe(true);
  });
  it('keeps good files, risks and steps without trusting broken provenance', () => {
    const read = readPlan({
      ...plan,
      scope: { files: [file, null] },
      approach: [step, {}],
      risks_and_assumptions: ['Slow.', 2],
      ticket_reference: { url: 3, id: '1' },
      generated_by: { agent: [], model: 'bad' },
    })!;
    expect(read.files).toEqual([file]);
    expect(read.steps).toEqual([step]);
    expect(read.risks).toEqual(['Slow.']);
    expect(read.issue).toBeUndefined();
    expect(read.writer).toBeUndefined();
  });
});

describe('Incomplete declarations', () => {
  const decision = { decision_summary: 'Move state.', rationale: 'Reuse.', related_adrs: [] };
  const split = { rationale: 'Size.', phases: [{ title: 'a' }, { title: 'b' }] };
  const verify = (over: object) => ({ verification: { ...verification, ...over } });
  const checks = (over: object) =>
    verify({ acceptance_criteria: [check, { ...check, id: 'c2', ...over }] });
  it.each([
    ['delivery', { delivery: null }],
    ['delivery', { delivery: 'some' }],
    ['delivery', { remaining_scope: 'stray' }],
    ['delivery', { delivery: 'full', remaining_scope: 'stray' }],
    ['remaining scope', { delivery: 'partial' }],
    ['remaining scope', { delivery: 'partial', remaining_scope: ' ' }],
    ...[
      null,
      { ...decision, decision_summary: 3 },
      { ...decision, rationale: '' },
      { ...decision, related_adrs: undefined },
      { ...decision, related_adrs: ['ADR-1', null] },
    ].map((value) => ['architectural decision', { new_architectural_decision: value }] as const),
    ['child runs', { decomposition: null }],
    ['child runs', { decomposition: { rationale: 'size', sub_plans: [{ title: 'a' }, null] } }],
    ['issue phases', { split_proposal: { ...split, phases: [{ title: 'a' }] } }],
    ['issue phases', { split_proposal: { ...split, rationale: ' ' } }],
    ['issue phases', { split_proposal: { ...split, phases: [...split.phases, { title: 3 }] } }],
    [
      'conflicting split declarations',
      { split_proposal: split, irreducible: { rationale: 'atomic' } },
    ],
    [
      'conflicting split declarations',
      { split_proposal: split, decomposition: { rationale: 'time', sub_plans: split.phases } },
    ],
    ['reason the change cannot be split', { irreducible: null }],
    ['reason the change cannot be split', { irreducible: { rationale: ' ' } }],
    ['atomicity basis', { irreducible: { rationale: 'atomic', atomicity_basis: 4 } }],
    ['scope removals', { scope_removals: [{ path: 'a', reason: '' }] }],
    ['scope removals', { scope_removals: [{ path: '', reason: 'b' }] }],
    ['exclusions', verify({ out_of_scope: null })],
    ['exclusions', verify({ out_of_scope: ['ok', null] })],
    ['acceptance surface', verify({ acceptance_surface: 'web' })],
    ['acceptance checks', verify({ acceptance_surface: 'none', acceptance_criteria: [check] })],
    ['acceptance checks', verify({ acceptance_criteria: null })],
    ['acceptance checks', verify({ acceptance_criteria: [check, null] })],
    ...[
      { statement: '' },
      { id: null },
      { blocking: 0 },
      { skip_expected: 'yes' },
      { requires_live_validation: null },
      { skip_expected: true },
      { skip_expected: true, expectation_basis: ' ' },
      { expectation_basis: 3 },
    ].map((value) => ['acceptance checks', checks(value)] as const),
  ] as const)('withholds answers on %s for %j', (gap, over) => {
    const read = readPlan({ ...plan, ...over })!;
    expect(read.gaps.has(gap)).toBe(true);
    expect(read.canAnswer).toBe(false);
    expect(read.summary).toBe(plan.summary);
  });
  it('preserves child titles when only a child model is malformed', () => {
    const read = readPlan({
      ...plan,
      decomposition: {
        rationale: 'Time.',
        sub_plans: [{ title: 'Write', model_recommendation: null }, { title: 'Read' }],
      },
    })!;
    expect(read.children?.parts.map((part) => part.title)).toEqual(['Write', 'Read']);
    expect([...read.gaps]).toEqual(['model recommendation']);
    expect(read.canAnswer).toBe(true);
  });
  it.each([
    null,
    {},
    { complexity_assessed: 'extreme', implement_model: 'a', rationale: 'b' },
    { complexity_assessed: 'low', implement_model: 3, rationale: 'b' },
    { complexity_assessed: 'high', implement_model: 'a', rationale: null },
  ])('keeps a model-only gap advisory for %j', (value) => {
    const read = readPlan({ ...plan, model_recommendation: value })!;
    expect([...read.gaps]).toEqual(['model recommendation']);
    expect(read.model).toBeUndefined();
    expect(read.canAnswer).toBe(true);
  });
});
