import { afterEach, describe, expect, it, vi } from 'vitest';
import { list, serve, type Reply } from '@/test-api';
import { readAcceptance } from './acceptance-result';

const outcome = (sequence: number, verdict: string) => ({
  sequence,
  category: 'acceptance_outcome_recorded',
  payload: { verdict, artifact_id: 'a' },
});
const read = async (
  outcomes: Reply,
  accepted: Reply = list(),
  skipped: Reply = list(),
  unshipped: Reply = list(),
) => {
  serve({
    '/v0/runs/r1/audit?limit=500&category=acceptance_outcome_recorded': outcomes,
    '/v0/runs/r1/audit?limit=500&category=acceptance_triage_arbitrated': accepted,
    '/v0/runs/r1/audit?limit=500&category=acceptance_skipped_out_of_scope': skipped,
    '/v0/runs/r1/audit?limit=500&category=acceptance_verdict_unshipped': unshipped,
  });
  return (await readAcceptance('r1'))('s1');
};
afterEach(() => vi.unstubAllGlobals());

describe('readAcceptance', () => {
  it('takes the newest result', async () => {
    expect(await read(list(outcome(1, 'failed'), outcome(5, 'passed')))).toBe('passed');
  });

  it('counts only an acceptance of the newest failure', async () => {
    const failed = list(outcome(1, 'failed'), outcome(5, 'failed'));
    expect(await read(failed, list({ sequence: 6, payload: { outcome_sequence: 1 } }))).toBe(
      'failed',
    );
    expect(await read(failed, list({ sequence: 6, payload: { outcome_sequence: 5 } }))).toBe(
      'accepted',
    );
  });

  it.each<[string, Reply, Reply?]>([
    ['a failed read', 500],
    ['a failed read of who accepted it', list(outcome(1, 'failed')), 500],
    ['more entries than one page', { ...list(outcome(1, 'passed')), next_cursor: 'x' }],
    ['an unreadable newest entry', list(outcome(1, 'passed'), { ...outcome(2, ''), payload: 1 })],
    ['a result it has no word for', list(outcome(1, 'splendid'))],
  ])('is unknown after %s', async (_, outcomes, accepted) => {
    expect(await read(outcomes, accepted)).toBe('unknown');
  });

  it('tells checks that were skipped on purpose from a missing result', async () => {
    expect(await read(list(), list(), list({ sequence: 3 }))).toBe('skipped');
  });

  it('drops a pass when the checks ran again and no result arrived', async () => {
    const passed = list(outcome(3, 'passed'));
    expect(await read(passed, list(), list(), list({ sequence: 4 }))).toBe('none');
    expect(await read(passed, list(), list(), list({ sequence: 2 }))).toBe('passed');
    expect(await read(passed, list(), list(), 500)).toBe('unknown');
  });

  it('reads a plan with nothing to check, which leaves no artifact', async () => {
    const entry = { ...outcome(3, ''), payload: { verdict: 'not_validated', criteria_total: 0 } };
    expect(await read(list(entry))).toBe('not_validated');
  });

  it('never gives one stage the result of another', async () => {
    const other = { ...outcome(5, 'passed'), stage_id: 's2' };
    expect(await read(list({ ...outcome(1, 'failed'), stage_id: 's1' }, other))).toBe('failed');
    expect(await read(list(other))).toBe('none');
  });

  it('is none when nothing is recorded', async () => {
    expect(await read(list())).toBe('none');
  });
});
