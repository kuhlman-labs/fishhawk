import { describe, expect, it } from 'vitest';
import type { AttentionItemKind } from '@/api/types';
import { DECISION_VERBS, isDrivePlaneVerb } from './decision-verbs';

const ALL_KINDS: AttentionItemKind[] = [
  'plan_gate',
  'clarification',
  'scope_amendment',
  'scope_completeness',
  'deploy_approval',
  'review_gate',
  'acceptance_disposition',
  'split_verdict',
  'paged_concern',
  'attend_human_led_campaign',
  'captain_request',
  'crew_escalation',
];

describe('DECISION_VERBS', () => {
  it('is exhaustive over every attention-item kind', () => {
    expect(Object.keys(DECISION_VERBS).sort()).toEqual([...ALL_KINDS].sort());
  });

  it('maps attend_human_led_campaign to an empty verb list (no decision endpoint)', () => {
    expect(DECISION_VERBS.attend_human_led_campaign).toEqual([]);
  });

  it('reserves the four request answers for the captain and none for references', () => {
    expect(DECISION_VERBS.captain_request).toEqual([
      'Send answer',
      'I did this',
      'Decline',
      'Dismiss',
    ]);
    expect(DECISION_VERBS.crew_escalation).toEqual([]);
  });

  it('offers NO drive-plane verb in any kind (the no-drive-plane-verbs criterion)', () => {
    for (const kind of ALL_KINDS) {
      for (const verb of DECISION_VERBS[kind]) {
        expect(isDrivePlaneVerb(verb), `${kind} verb "${verb}" is a drive-plane verb`).toBe(false);
      }
    }
  });
});

describe('isDrivePlaneVerb', () => {
  it('matches re-execution / routing verbs (case-insensitive, word-boundary)', () => {
    for (const label of ['Retry', 'Dispatch', 'Fix-up', 'Regenerate', 're-run', 'Reap failure']) {
      expect(isDrivePlaneVerb(label), `"${label}" should match`).toBe(true);
    }
  });

  it('does NOT match the decision verbs the panels render', () => {
    for (const label of ['Approve', 'Reject', 'Deny', 'Waive', 'Defer', 'Accept']) {
      expect(isDrivePlaneVerb(label), `"${label}" should not match`).toBe(false);
    }
  });
});
