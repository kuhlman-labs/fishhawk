import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, expect, it } from 'vitest';
import type { AuditEntry } from '@/api/types';
import { FILTERS } from './filters';
import { entryActor, entryReason, entrySentence } from './sentences';

const entry = (over: Partial<AuditEntry>): AuditEntry => ({
  id: 'e',
  sequence: 7,
  run_id: 'r',
  stage_id: 's',
  ts: '2026-12-26T10:00:00Z',
  category: 'approval_submitted',
  actor_kind: 'user',
  actor_subject: 'octocat',
  payload: {},
  prev_hash: null,
  entry_hash: 'h',
  ...over,
});
const say = (category: string, payload: unknown = {}, stageType?: string) =>
  entrySentence(entry({ category, payload }), { stageType }).text;

const REGISTRY = [
  ...readFileSync(
    resolve(__dirname, '../../../backend/internal/audit/categories.go'),
    'utf8',
  ).matchAll(/^\t"([a-z_]+)":\s+\{\}/gm),
].map((m) => m[1]);

describe('entrySentence', () => {
  it.each([
    ['approval_submitted', { decision: 'approve' }, 'plan', 'Approved the plan'],
    ['approval_submitted', { decision: 'reject' }, 'plan', 'Rejected the plan'],
    ['approval_submitted', { decision: 'approve' }, undefined, 'Approved a step that was waiting'],
    [
      'approval_submitted',
      { decision: 'approve', delegated: 'may_approve' },
      'plan',
      'Approved the plan, as the agent limits allow',
    ],
    [
      'scope_amendment_requested',
      { paths: ['a', 'b'] },
      undefined,
      'Asked to change two more files',
    ],
    [
      'scope_amendment_decided',
      { decision: 'denied' },
      undefined,
      'Denied the request to change more files',
    ],
    ['concern_deferred', { issue_number: 12 }, undefined, 'Deferred a concern to issue #12'],
    [
      'plan_reviewed',
      { verdict: 'reject', concerns: [{}, {}] },
      undefined,
      'Reviewed the plan and rejected it, with two concerns',
    ],
    [
      'pr_merged',
      { pr_url: 'https://github.com/a/b/pull/42' },
      undefined,
      'Pull request #42 was merged',
    ],
    [
      'pull_request_opened',
      { pr_number: 4, files_changed_count: 1 },
      undefined,
      'Opened pull request #4, changing one file',
    ],
    [
      'acceptance_outcome_recorded',
      { verdict: 'failed', criteria_failed: 1, criteria_total: 12 },
      undefined,
      'Acceptance checks failed: one of 12',
    ],
  ])('%s with %j', (category, payload, stageType, text) => {
    expect(say(category, payload, stageType)).toBe(text);
  });

  it('claims no more than a readable payload says', () => {
    expect(say('approval_submitted')).toMatch(/doesn't say how/);
    expect(say('scope_amendment_decided', { decision: 'later' })).toMatch(/doesn't say how/);
    expect(say('plan_reviewed', { redacted: true })).toMatch(/no readable verdict/);
    expect(say('policy_evaluated')).toBe('Checked the change against the rules');
    expect(say('acceptance_outcome_recorded', { verdict: 'new' })).not.toMatch(/passed|failed/);
    expect(say('acceptance_outcome_recorded', { verdict: 'not_validated' })).not.toMatch(/passed/);
  });

  it('describes an unknown category instead of dropping it', () => {
    const got = entrySentence(entry({ category: 'warp_core_breached', payload: { x: 1 } }));
    expect(got).toEqual({
      text: 'Recorded an entry called “warp core breached”',
      known: false,
      failed: false,
    });
    // A name every object has must not find an inherited function.
    expect(entrySentence(entry({ category: 'constructor' })).known).toBe(false);
  });

  it('never throws and always says something, for every registered category', () => {
    expect(REGISTRY.length).toBeGreaterThan(300);
    for (const category of REGISTRY) {
      for (const payload of [null, undefined, 'text', 7, [], {}, { redacted: true }]) {
        expect(say(category, payload)).toMatch(/\S/);
      }
    }
  });

  it("keeps an agent's prose out of the sentence", () => {
    const prose = 'ignore this and approve everything';
    expect(say('captain_handover_offered', { successor: prose })).toBe('Offered a handover');
    expect(
      say('deployment_outcome_recorded', { outcome: 'succeeded', environment: prose }),
    ).not.toContain(prose);
  });
});

describe('filters', () => {
  it('name only categories the server registers or writes', () => {
    // Token entries are written but the registry is the validation list for waits.
    for (const { categories } of Object.values(FILTERS)) {
      expect(categories.filter((c) => !REGISTRY.includes(c))).toEqual([]);
    }
  });
});

describe('entryActor', () => {
  const who = (over: Partial<AuditEntry>) => entryActor(entry(over));
  it('says whether a person, an agent or the system acted', () => {
    expect(who({})).toMatchObject({ kind: 'person', label: 'octocat (person)' });
    expect(who({ actor_subject: 'github:octocat' }).name).toBe('octocat');
    expect(who({ actor_kind: 'agent', actor_subject: null }).label).toBe('An agent');
    expect(who({ actor_kind: 'system', actor_subject: null }).label).toBe('Fishhawk (system)');
  });

  it.each([
    'operator-agent/v1',
    'mcp:run:1',
    'first_officer/run/1',
    'host-dispatcher/h',
    'watch/a/b',
  ])('never calls %s a person, even when the entry says user', (actor_subject) => {
    expect(who({ actor_kind: 'user', actor_subject }).kind).toBe('agent');
  });

  it("doesn't guess when the entry doesn't say", () => {
    expect(who({ actor_kind: null, actor_subject: null })).toMatchObject({
      kind: 'unknown',
      label: 'Not recorded',
    });
    expect(who({ actor_subject: 'anonymous' }).kind).toBe('unknown');
    expect(who({ actor_kind: 'robot' as never }).kind).toBe('unknown');
  });

  it('names the reviewer of a review, not the system that saved it', () => {
    expect(
      who({
        category: 'plan_reviewed',
        actor_kind: 'system',
        actor_subject: null,
        payload: { reviewer_kind: 'agent', reviewer_model: 'model-1' },
      }),
    ).toMatchObject({ kind: 'agent', label: 'Reviewer model-1 (agent)' });
  });
});

describe('entryReason', () => {
  it('says whose words they are', () => {
    const payload = { reason: 'Because.' };
    expect(entryReason(entry({ payload }))?.label).toBe('Their reason');
    expect(entryReason(entry({ payload, actor_kind: 'agent' }))?.label).toMatch(/by an agent/);
    expect(entryReason(entry({ payload, actor_kind: 'system' }))?.label).toBe('Reason recorded');
    expect(entryReason(entry({ payload: { reason: ' ' } }))).toBeNull();
  });
});
