import { describe, expect, it } from 'vitest';
import type { RepoDelegationAction, RepoDelegationWorkflow } from '@/api/captain';
import {
  answerFor,
  answersFor,
  combinedAnswers,
  fileLimitLevels,
  levelsBelow,
} from './limit-words';

const action = (over: Partial<RepoDelegationAction>): RepoDelegationAction => ({
  action: 'merge',
  mode: 'gated',
  source: 'tier',
  ...over,
});
const workflow = (id: string, matrix: RepoDelegationAction[]): RepoDelegationWorkflow => ({
  id,
  matrix,
  content_hash: id,
});

describe('answers', () => {
  it('says yes only for an automatic action, with its condition', () => {
    expect(answerFor(action({ mode: 'auto', condition: 'gates_resolved_ci_green' }))).toBe(
      'Yes, when nothing waits for approval, no concern is open and required checks pass.',
    );
    expect(answerFor(action({}))).toBe('No. A person decides.');
    expect(answerFor(action({ mode: 'report' }))).toBe('No. Agents suggest, and a person decides.');
  });

  it('includes a severity threshold', () => {
    expect(
      answerFor(action({ mode: 'auto', condition: 'convergent_concerns', min_severity: 'high' })),
    ).toContain('from high severity up');
  });

  it('names what it does not recognize instead of guessing', () => {
    expect(answerFor(action({ mode: 'auto', condition: 'full_moon' }))).toContain(
      "a condition this page doesn't know: full_moon",
    );
    expect(answerFor(action({ mode: 'auto' }))).toBe('Yes. No condition was reported.');
    expect(answerFor(action({ mode: 'sometimes' as 'auto' }))).toContain('Unknown');
    // Not a lookup on Object.prototype.
    expect(answerFor(action({ mode: 'auto', condition: 'constructor' }))).toContain('constructor');
  });

  it('reads no rules at all as a person deciding, but a gap in them as unknown', () => {
    expect(answersFor(workflow('a', [])).map((a) => a.answer)).toEqual(
      Array(5).fill('No. A person decides.'),
    );
    const merge = answersFor(workflow('a', [action({ action: 'approve' })])).at(-1);
    expect(merge).toMatchObject({ action: 'merge', allowed: false });
    expect(merge?.answer).toContain('Unknown');
  });
});

describe('combinedAnswers', () => {
  it('keeps kinds of work with different answers apart, allowed first', () => {
    const [, , , , merge] = combinedAnswers([
      workflow('a', []),
      workflow('b', [action({ mode: 'auto', condition: 'gates_resolved_ci_green' })]),
      workflow('c', []),
    ]);
    expect(merge.action).toBe('merge');
    expect(merge.answers.map((a) => [a.allowed, a.workflows])).toEqual([
      [true, ['b']],
      [false, ['a', 'c']],
    ]);
  });

  it('adds another action only where agents may act or it is unknown', () => {
    const rows = combinedAnswers([
      workflow('a', [
        action({ action: 'hygiene', mode: 'auto', condition: 'objective_reversible' }),
        action({ action: 'ordering' }),
        action({ action: 'novel', mode: 'odd' as 'auto' }),
      ]),
    ]);
    expect(rows.map((r) => r.action)).toEqual([
      'approve',
      'fixup',
      'retry',
      'waive',
      'merge',
      'hygiene',
      'novel',
    ]);
  });
});

describe('only lower levels are offered', () => {
  it('stops below the current level, and offers nothing when it is unknown', () => {
    expect(levelsBelow('high')).toEqual(['medium', 'low']);
    expect(levelsBelow('medium')).toEqual(['low']);
    expect(levelsBelow('low')).toEqual([]);
    expect(levelsBelow(undefined)).toEqual([]);
  });

  it('caps a file limit at the proposed level, or below the current one without it', () => {
    expect(fileLimitLevels('high', '')).toEqual(['medium', 'low']);
    expect(fileLimitLevels('high', 'medium')).toEqual(['medium', 'low']);
    expect(fileLimitLevels('high', 'low')).toEqual(['low']);
    expect(fileLimitLevels('low', '')).toEqual([]);
    expect(fileLimitLevels(undefined, '')).toEqual([]);
  });
});
