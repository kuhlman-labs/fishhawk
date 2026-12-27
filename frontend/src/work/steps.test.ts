import { describe, expect, it } from 'vitest';
import type { CampaignItemAwaitingHostDispatcher, Run, Stage } from '@/api/types';
import { starterProblem } from './campaign-item';
import type { AcceptanceResult } from './acceptance-result';
import { failureSentence, progressSentence, stepsOf } from './steps';

const stage = (type: string, state: string, sequence = 1, over = {}) =>
  ({ id: `${type}${sequence}`, type, state, sequence, failure_category: null, ...over }) as Stage;
const words = (stages: Stage[], acceptance: AcceptanceResult = 'passed') =>
  stepsOf(stages, 'not_merged', () => acceptance).map((s) => `${s.name}: ${s.state.label}`);

describe('stepsOf', () => {
  it('never hides a failed deploy behind a later one', () => {
    expect(words([stage('deploy', 'pending', 2), stage('deploy', 'failed', 1)])).toEqual([
      'Deploy 1 of 2: Failed',
      'Deploy 2 of 2: Not started',
    ]);
  });

  it.each([
    ['failed', 'Failed'],
    ['accepted', 'Failed, then accepted'],
    ['undecidable', "Couldn't tell"],
    ['not_validated', 'Nothing checked'],
    ['skipped', 'Done'],
    ['none', 'No result'],
    ['unknown', 'Unknown result'],
    ['passed', 'Done'],
  ] as const)('reads finished acceptance checks that ended as %s', (result, label) => {
    const stages = [stage('review', 'succeeded', 1), stage('acceptance', 'succeeded', 2)];
    expect(words(stages, result)).toEqual([`Check: ${label}`]);
  });

  it.each([
    [['succeeded', 'failed'], 'Failed'],
    [['failed', 'awaiting_approval'], 'Failed'],
    [['succeeded', 'awaiting_approval'], 'Needs a person'],
    [['running', 'pending'], 'Checking'],
    [['succeeded', 'pending'], 'Not started'],
    [['succeeded', 'made_up'], 'Unknown state'],
    [['succeeded', 'superseded'], 'Done'],
  ])('reads review and acceptance %j as one step', ([review, acceptance], label) => {
    expect(words([stage('review', review, 1), stage('acceptance', acceptance, 2)])).toEqual([
      `Check: ${label}`,
    ]);
  });

  it('keeps a step of a kind it does not know', () => {
    expect(words([stage('canary', 'running')])).toEqual(['Step "canary": In progress']);
  });

  it('says when a failure has no category', () => {
    expect(failureSentence(stage('plan', 'failed'))).toBe(
      'Planning failed. Fishhawk has no category for the cause.',
    );
  });
});

describe('progressSentence', () => {
  const sentence = (acceptance: AcceptanceResult, state = 'succeeded') =>
    progressSentence(
      { state: 'running' } as Run,
      stepsOf(
        [stage('implement', 'succeeded', 1), stage('acceptance', state, 2)],
        'not_merged',
        () => acceptance,
      ),
      'not_merged',
    );

  it('moves on from checks that are over, but not from failed ones', () => {
    expect(sentence('skipped')).toBe('Merge: not merged.');
    expect(sentence('not_validated')).toBe('Merge: not merged.');
    expect(sentence('failed')).toBe('Check: failed.');
    expect(sentence('passed', 'pending')).toBe('Check: not started.');
  });
});

describe('starterProblem', () => {
  it('has words for every state, and says so for one it does not know', () => {
    const states = [
      'live',
      'waiting',
      'in_flight',
      'held',
      'refusing',
      'capped',
      'paused',
      'stale',
      'absent',
    ];
    for (const state of states) {
      const text = starterProblem({ state } as CampaignItemAwaitingHostDispatcher);
      expect(text).not.toContain("doesn't know");
    }
    const odd = { state: 'on_fire' } as unknown as CampaignItemAwaitingHostDispatcher;
    expect(starterProblem(odd)).toContain('on_fire');
  });

  it('names the reason for a refusal', () => {
    expect(starterProblem({ state: 'refusing', host: 'mini', refusal_code: 'budget' })).toBe(
      "Fishhawk can't start an agent on mini (budget)",
    );
  });
});
