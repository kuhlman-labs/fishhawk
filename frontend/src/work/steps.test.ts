import { describe, expect, it } from 'vitest';
import type { CampaignItemAwaitingHostDispatcher, Stage } from '@/api/types';
import { starterProblem } from './campaign-item';
import { failureSentence, stepsOf } from './steps';

const stage = (type: string, state: string, sequence = 1, over = {}) =>
  ({ id: `${type}${sequence}`, type, state, sequence, failure_category: null, ...over }) as Stage;
const words = (stages: Stage[]) =>
  stepsOf(stages, 'not_merged').map((s) => `${s.name}: ${s.state.label}`);

describe('stepsOf', () => {
  it('lets the newest attempt speak for a step', () => {
    expect(words([stage('plan', 'succeeded', 2), stage('plan', 'failed', 1)])).toEqual([
      'Plan: Done',
    ]);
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
