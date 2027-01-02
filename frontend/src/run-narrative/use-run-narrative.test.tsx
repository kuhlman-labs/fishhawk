import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { Artifact, AuditEntry, GateView, PaginatedList, Run, Stage } from '@/api/types';

/*
 * The whole @/api/client module is mocked: the loader's default client is
 * the real `api` object, so these tests exercise the production wiring (no
 * injected client) and each case rejects exactly the read it is about.
 */
vi.mock('@/api/client', () => ({
  api: {
    getRun: vi.fn(),
    listRunStages: vi.fn(),
    getRunGateView: vi.fn(),
    listRunAudit: vi.fn(),
    listStageArtifacts: vi.fn(),
    getArtifact: vi.fn(),
  },
}));

import { api } from '@/api/client';
import { AUDIT_MAX_PAGES, loadRunNarrative } from './use-run-narrative';

const m = vi.mocked(api);
const RUN = 'rrrrrrrr-0000-0000-0000-000000000000';

const run: Run = {
  id: RUN,
  repo: 'o/r',
  workflow_id: 'feature_change',
  workflow_sha: 'sha',
  trigger_source: 'github_issue',
  trigger_ref: 'issue:1',
  state: 'running',
  retry_attempt: 0,
  max_retries_snapshot: 1,
  created_at: 'T',
  updated_at: 'T',
};

function stage(id: string, sequence: number, type: string, state: Stage['state']): Stage {
  return {
    id,
    run_id: RUN,
    sequence,
    // The acceptance stage's wire type is absent from the StageType union
    // (see types.ts); the narrative must not depend on it.
    type: type as Stage['type'],
    executor: { kind: 'agent', ref: 'claude' },
    state,
    started_at: null,
    ended_at: null,
    failure_category: null,
    failure_reason: null,
    created_at: 'T',
    updated_at: 'T',
  };
}

const stages = [
  stage('st-plan', 1, 'plan', 'succeeded'),
  stage('st-impl', 2, 'implement', 'succeeded'),
  stage('st-acc', 3, 'acceptance', 'succeeded'),
  stage('st-rev', 4, 'review', 'awaiting_approval'),
];

let seq = 0;
function entry(category: string, payload: unknown, stage_id: string | null = null): AuditEntry {
  seq++;
  return {
    id: `e${seq}`,
    sequence: seq,
    run_id: RUN,
    stage_id,
    ts: 'T',
    category,
    actor_kind: 'user',
    actor_subject: 'github:octo',
    payload,
    prev_hash: null,
    entry_hash: `hash-${seq}`,
  };
}

const planArtifact: Artifact = {
  id: 'art-plan',
  stage_id: 'st-plan',
  kind: 'plan',
  schema_version: 'standard_v1',
  content_hash: 'sha256:plan',
  created_at: 'T',
};
const planContent = {
  plan_version: 'standard_v1',
  ticket_reference: { type: 'github_issue', url: 'u', id: '1' },
  generated_by: { agent: 'a', model: 'm', timestamp: 't' },
  summary: 'Do it',
  scope: {
    files: [
      { path: 'a.ts', operation: 'modify' },
      { path: 'b.ts', operation: 'create' },
    ],
  },
  approach: [{ step: 1, description: 'x' }],
  verification: {
    test_strategy: 't',
    rollback_plan: 'r',
    acceptance_criteria: [
      { id: 'c-one', statement: 'one', source: 'explicit' },
      { id: 'c-two', statement: 'two', source: 'explicit' },
    ],
  },
};
const acceptanceArtifact: Artifact = {
  id: 'art-acc',
  stage_id: 'st-acc',
  kind: 'acceptance',
  schema_version: null,
  content_hash: 'sha256:acc',
  created_at: 'T',
  // Historical object-keyed criteria: normalized before any guard runs.
  content: { verdict: 'passed', criteria: { 'c-one': { result: 'passed' } } },
};

let audit: Record<string, AuditEntry[]>;
let gateView: GateView;

function resetFixture() {
  seq = 0;
  audit = {
    plan_reviewed: [
      entry(
        'plan_reviewed',
        {
          reviewer_kind: 'agent',
          reviewer_model: 'model-a',
          authority: 'advisory',
          verdict: 'approve_with_concerns',
          concerns: [{ severity: 'high', category: 'correctness', note: 'n1' }],
        },
        'st-plan',
      ),
    ],
    implement_reviewed: [],
    policy_evaluated: [
      entry(
        'policy_evaluated',
        {
          diff: [
            { path: 'a.ts', status: 'M' },
            { path: 'z.ts', status: 'A' },
          ],
        },
        'st-impl',
      ),
    ],
    acceptance_outcome_recorded: [
      entry(
        'acceptance_outcome_recorded',
        {
          artifact_id: 'art-acc',
          content_hash: 'sha256:acc',
          verdict: 'passed',
          criteria_passed: 1,
          criteria_total: 1,
        },
        'st-acc',
      ),
    ],
    acceptance_verdict_unshipped: [],
    approval_submitted: [
      entry(
        'approval_submitted',
        { decision: 'approve', identity: { provider: 'github', subject: 'github:octo' } },
        'st-plan',
      ),
    ],
    approval_predicate_rejected: [entry('approval_predicate_rejected', {}, 'st-plan')],
    merge_verdict_recorded: [],
    merge_observation_recorded: [],
    pr_closed_without_merge: [],
    pr_merged: [],
    run_auto_driven: [entry('run_auto_driven', {})],
  };
  gateView = {
    run_id: RUN,
    open: [
      {
        id: 'c1',
        stage_kind: 'plan',
        origin_review_sequence: 1,
        reviewer_model: 'model-a',
        severity: 'high',
        category: 'correctness',
        state: 'raised',
        note: 'n1',
        has_suggested_patch: false,
      },
    ],
    settled: [],
    suppressed_relitigations: [],
    history_incomplete: false,
    review_history: {
      rounds_status: 'ok',
      verdicts_status: 'ok',
      commits_status: 'ok',
      children_status: 'ok',
      unavailable_sources: [],
      rounds: [],
      unmatched_verdicts: [{ sequence: 9, verdict: 'reject', head_sha: 'other' }],
      post_review_commits: [],
      has_children: false,
    },
  };
}

function wireMocks() {
  m.getRun.mockResolvedValue(run);
  m.listRunStages.mockResolvedValue({ items: stages });
  m.getRunGateView.mockResolvedValue(gateView);
  m.listRunAudit.mockImplementation(async (_runId, params) => {
    const items = audit[params?.category ?? ''];
    if (!items) throw new Error(`unexpected category ${params?.category}`);
    return { items, next_cursor: null };
  });
  m.listStageArtifacts.mockImplementation(async (stageId) =>
    stageId === 'st-plan' ? { items: [planArtifact] } : { items: [] },
  );
  m.getArtifact.mockImplementation(async (id) => {
    if (id === 'art-plan') return { ...planArtifact, content: planContent };
    if (id === 'art-acc') return acceptanceArtifact;
    throw new Error(`no artifact ${id}`);
  });
}

beforeEach(() => {
  vi.resetAllMocks();
  resetFixture();
  wireMocks();
});

describe('loadRunNarrative — happy path', () => {
  it('derives every section with no degrade notes', async () => {
    const n = await loadRunNarrative(RUN);
    expect(n.degraded).toEqual([]);
    expect(n.run.id).toBe(RUN);
    expect(n.sections.plan.model?.summary).toBe('Do it');
    expect(n.sections.verdicts.model?.verdicts[0].concerns[0].lifecycle).toBe('raised');
    expect(n.sections.diff.model).toMatchObject({
      declaredOnly: ['b.ts'],
      stagedOnly: ['z.ts'],
      both: ['a.ts'],
    });
    // Acceptance keys off the outcome entry, not stage.type ('acceptance' is not a StageType).
    expect(n.sections.acceptance.model?.outcome?.verdict).toBe('passed');
    expect(n.sections.acceptance.model?.rows?.map((r) => [r.id, r.status])).toEqual([
      ['c-one', 'passed'],
      ['c-two', 'pending'],
    ]);
    expect(n.sections.approvals.model?.[0].identity).toEqual({
      provider: 'github',
      subject: 'github:octo',
    });
    expect(n.sections.merge.model).toEqual({ merge: null, unavailable: [] });
  });

  it('bounds each category read to the server limit', async () => {
    await loadRunNarrative(RUN);
    for (const [, p] of m.listRunAudit.mock.calls) expect(p?.limit).toBe(500);
  });
});

describe('loadRunNarrative — per-section degrade', () => {
  it('rejects only when getRun rejects', async () => {
    m.getRun.mockRejectedValue(new Error('404 run'));
    await expect(loadRunNarrative(RUN)).rejects.toThrow('404 run');
  });

  describe('keeps independently readable evidence', () => {
    async function load() {
      const n = await loadRunNarrative(RUN);
      expect(m.getRunGateView).toHaveBeenCalledExactlyOnceWith(RUN);
      expect(n.degraded).toEqual(n.sections.verdicts.notes);
      expect(n.sections.plan.model?.summary).toBe('Do it');
      expect(n.sections.diff.model?.both).toEqual(['a.ts']);
      expect(n.sections.acceptance.model?.outcome?.verdict).toBe('passed');
      expect(n.sections.approvals.model).toHaveLength(1);
      expect(n.sections.merge.model?.unavailable).toEqual([]);
      return n.sections.verdicts;
    }

    it.each([
      ['plan', ['plan_reviewed'], ['implement']],
      ['change', ['implement_reviewed'], ['plan']],
      ['both', ['plan_reviewed', 'implement_reviewed'], []],
    ] as const)('when %s review reads fail', async (_, failed, kept) => {
      audit.implement_reviewed = [entry('implement_reviewed', { verdict: 'approve' })];
      for (const category of failed) delete audit[category];
      const { model, notes } = await load();
      expect(notes.map((n) => n.read)).toEqual(failed.map((c) => 'audit:' + c));
      expect(notes.every((n) => n.kind === 'read_failed')).toBe(true);
      expect(JSON.stringify(notes)).not.toContain('unexpected category');
      expect(model?.verdicts.map((v) => v.stageKind)).toEqual(kept);
      expect(model?.history.gate?.open[0].id).toBe('c1');
      expect(model?.history.unmatched[0].head_sha).toBe('other');
    });

    it.each(['missing', 'failed', 'foreign', 'timed out'])('when the gate is %s', async (mode) => {
      if (mode === 'missing') m.getRunGateView.mockResolvedValue(undefined!);
      if (mode === 'failed')
        m.getRunGateView.mockRejectedValue(new Error('gate_view_unconfigured'));
      if (mode === 'foreign')
        m.getRunGateView.mockResolvedValue({ ...gateView, run_id: 'another' });
      if (mode === 'timed out') {
        vi.useFakeTimers();
        m.getRunGateView.mockReturnValue(new Promise(() => {}));
      }
      try {
        const pending = load();
        if (mode === 'timed out') {
          const done = vi.fn();
          void pending.then(done);
          await vi.advanceTimersByTimeAsync(19_999);
          expect(done).not.toHaveBeenCalled();
          await vi.advanceTimersByTimeAsync(1);
          expect(done).toHaveBeenCalledTimes(1);
        }
        const { model, notes } = await pending;
        expect(notes).toEqual([
          {
            section: 'verdicts',
            kind: 'read_failed',
            read: 'getRunGateView',
            message: "Fishhawk couldn't read review evidence. Reload the page to try again.",
          },
        ]);
        expect(model?.history.gate).toBeNull();
        expect(model?.verdicts[0].concerns[0].lifecycle).toBe('unavailable');
      } finally {
        vi.useRealTimers();
      }
    });

    it('names partial history once and keeps its readable siblings', async () => {
      m.getRunGateView.mockResolvedValue({
        ...gateView,
        review_history: { ...gateView.review_history!, commits_status: 'unavailable' },
        history_incomplete: true,
        history_gaps: ['stage_fixup_triggered', 'stage_fixup_triggered'],
      });
      const { model, notes } = await load();
      expect(notes).toEqual([
        expect.objectContaining({
          kind: 'incomplete',
          read: 'getRunGateView',
          message:
            "Fishhawk couldn't read fix-up attempts and recorded commits. Reload the page to try again.",
        }),
      ]);
      expect(model?.history.unmatched[0].head_sha).toBe('other');
      expect(model?.verdicts[0].concerns[0].lifecycle).toBe('raised');
    });

    it('keeps the ledger when review history is missing', async () => {
      m.getRunGateView.mockResolvedValue({ ...gateView, review_history: undefined });
      const { model, notes } = await load();
      expect(notes[0].kind).toBe('incomplete');
      expect(model?.history.gaps).toEqual(['review history']);
      expect(model?.verdicts[0].concerns[0].lifecycle).toBe('raised');
    });

    it.each([
      ['bad payload', entry('implement_reviewed', 'garbage')],
      ['foreign run', { ...entry('implement_reviewed', { verdict: 'approve' }), run_id: 'child' }],
      ['wrong category', entry('plan_reviewed', { verdict: 'approve' })],
      ['null entry', null!],
    ])('counts an undecodable review verdict with %s', async (_, bad) => {
      audit.implement_reviewed = [
        bad,
        entry('implement_reviewed', { verdict: 'reject', head_sha: 'local' }),
      ];
      const { model, notes } = await load();
      expect(notes).toEqual([
        expect.objectContaining({
          kind: 'unreadable',
          message: 'One review verdict was unreadable. Reload the page to try again.',
        }),
      ]);
      expect(model?.verdicts.map((v) => v.headSha)).toEqual([undefined, 'local']);
      expect(model?.history.unmatched[0].sequence).toBe(9);
    });

    it('names every missing read when the entire review section fails', async () => {
      delete audit.plan_reviewed;
      delete audit.implement_reviewed;
      m.getRunGateView.mockRejectedValue(new Error('down'));
      const { model, notes } = await load();
      expect(model).toBeNull();
      expect(notes.map((n) => n.read)).toEqual([
        'audit:plan_reviewed',
        'audit:implement_reviewed',
        'getRunGateView',
      ]);
    });
  });

  it('no plan stage → "no plan artifact" and "declared scope unavailable" while the staged column still renders', async () => {
    m.listRunStages.mockResolvedValue({ items: stages.filter((s) => s.type !== 'plan') });
    const n = await loadRunNarrative(RUN);
    expect(n.sections.plan.model).toBeNull();
    expect(n.sections.plan.notes[0]).toMatchObject({
      kind: 'absent',
      message: 'no plan artifact (run has no plan stage)',
    });
    expect(n.sections.diff.notes[0]).toMatchObject({ message: 'declared scope unavailable' });
    expect(n.sections.diff.model).toMatchObject({ declared: null, staged: ['a.ts', 'z.ts'] });
    expect(n.sections.acceptance.notes[0].message).toMatch(/criteria inventory unavailable/);
  });

  it('a plan stage with no plan artifact → "no plan artifact"', async () => {
    m.listStageArtifacts.mockResolvedValue({ items: [] });
    const n = await loadRunNarrative(RUN);
    expect(n.sections.plan.notes[0].message).toBe(
      'no plan artifact (plan stage has no plan artifact)',
    );
  });

  it('a non-standard_v1 plan artifact → unreadable', async () => {
    m.getArtifact.mockImplementation(async (id) =>
      id === 'art-plan'
        ? { ...planArtifact, content: { plan_version: 'standard_v2' } }
        : acceptanceArtifact,
    );
    const n = await loadRunNarrative(RUN);
    expect(n.sections.plan.notes[0]).toMatchObject({ kind: 'unreadable' });
  });

  it('a rejected artifacts read → plan read_failed', async () => {
    m.listStageArtifacts.mockRejectedValue(new Error('boom'));
    const n = await loadRunNarrative(RUN);
    expect(n.sections.plan.notes[0]).toMatchObject({
      kind: 'read_failed',
      message: 'no plan artifact: boom',
    });
  });

  it('a rejected stages read degrades the plan, not the page', async () => {
    m.listRunStages.mockRejectedValue(new Error('stages down'));
    const n = await loadRunNarrative(RUN);
    expect(n.stages).toBeNull();
    expect(n.sections.plan.notes[0].kind).toBe('read_failed');
    expect(n.sections.approvals.model).toHaveLength(1);
  });

  it('no policy_evaluated entry → "staged scope not yet evaluated" and the declared scope still lists', async () => {
    audit.policy_evaluated = [];
    const n = await loadRunNarrative(RUN);
    expect(n.sections.diff.notes).toEqual([
      expect.objectContaining({ kind: 'absent', message: 'staged scope not yet evaluated' }),
    ]);
    expect(n.sections.diff.model).toMatchObject({ declared: ['a.ts', 'b.ts'], staged: null });
  });

  it('keeps the built files when a later step reports none', async () => {
    const [built] = audit.policy_evaluated;
    Object.assign(built.payload as object, { stage_type: 'implement' });
    audit.policy_evaluated.push(
      entry('policy_evaluated', { stage_type: 'acceptance', diff: [] }, 'st-acc'),
    );
    const narrative = await loadRunNarrative(RUN);
    expect(narrative.sections.diff.notes).toEqual([]);
    expect(JSON.stringify(narrative.sections.diff.model)).toContain('z.ts');
  });

  it('marks a result from before a round that is running or never reported', async () => {
    const earlier = async () => (await loadRunNarrative(RUN)).sections.acceptance.model?.earlier;
    expect(await earlier()).toBeUndefined();
    audit.acceptance_verdict_unshipped = [entry('acceptance_verdict_unshipped', {}, 'st-acc')];
    expect(await earlier()).toBe('no_new_result');
    m.listRunStages.mockResolvedValue({
      items: stages.map((s) => (s.id === 'st-acc' ? { ...s, state: 'running' } : s)),
    });
    expect(await earlier()).toBe('running_again');
  });

  it('reads a plan with nothing to check without a warning', async () => {
    audit.acceptance_outcome_recorded = [
      entry('acceptance_outcome_recorded', { verdict: 'not_validated' }, 'st-acc'),
    ];
    const { model, notes } = (await loadRunNarrative(RUN)).sections.acceptance;
    expect(notes).toEqual([]);
    expect(model?.outcome?.verdict).toBe('not_validated');
  });

  it('never hides one stage that failed behind another that passed', async () => {
    const failed = { ...audit.acceptance_outcome_recorded[0], id: 'e0', sequence: 0 };
    failed.stage_id = 'st-acc-1';
    failed.payload = { ...(failed.payload as object), verdict: 'failed' };
    audit.acceptance_outcome_recorded.push(failed);
    const { model } = (await loadRunNarrative(RUN)).sections.acceptance;
    expect(model?.outcome?.verdict).toBe('failed');
  });

  it('an undecodable policy_evaluated payload → staged scope unreadable', async () => {
    audit.policy_evaluated = [entry('policy_evaluated', { passed: true })];
    const n = await loadRunNarrative(RUN);
    expect(n.sections.diff.notes[0]).toMatchObject({ kind: 'unreadable' });
  });

  it('a rejected policy_evaluated read → staged scope unavailable', async () => {
    const base = m.listRunAudit.getMockImplementation()!;
    m.listRunAudit.mockImplementation(async (id, p) => {
      if (p?.category === 'policy_evaluated') throw new Error('403');
      return base(id, p);
    });
    const n = await loadRunNarrative(RUN);
    expect(n.sections.diff.notes[0]).toMatchObject({
      kind: 'read_failed',
      message: 'staged scope unavailable: 403',
    });
  });

  it('acceptance artifact read rejecting keeps the recorded verdict + tallies, rows unavailable', async () => {
    m.getArtifact.mockImplementation(async (id) => {
      if (id === 'art-plan') return { ...planArtifact, content: planContent };
      throw new Error('artifact 500');
    });
    const n = await loadRunNarrative(RUN);
    const acc = n.sections.acceptance;
    expect(acc.model?.outcome?.verdict).toBe('passed');
    expect(acc.model?.outcome?.tallies.total).toBe(1);
    expect(acc.model?.rows).toBeNull();
    expect(acc.notes[0]).toMatchObject({
      kind: 'read_failed',
      message: 'per-criterion evidence unavailable: artifact 500',
    });
  });

  it('an unreadable acceptance artifact (no verdict) → "unreadable acceptance artifact"', async () => {
    m.getArtifact.mockImplementation(async (id) => {
      if (id === 'art-plan') return { ...planArtifact, content: planContent };
      return { ...acceptanceArtifact, content: { pr_number: 1, pr_url: 'u' } };
    });
    const n = await loadRunNarrative(RUN);
    expect(n.sections.acceptance.model?.rows).toBeNull();
    expect(n.sections.acceptance.notes[0].message).toMatch(/^unreadable acceptance artifact/);
  });

  it('no acceptance outcome yet → every plan criterion pending, no artifact read', async () => {
    audit.acceptance_outcome_recorded = [];
    const n = await loadRunNarrative(RUN);
    expect(n.sections.acceptance.model?.outcome).toBeNull();
    expect(n.sections.acceptance.model?.rows?.map((r) => r.status)).toEqual(['pending', 'pending']);
    expect(m.getArtifact).not.toHaveBeenCalledWith('art-acc');
  });

  it('a rejected acceptance outcome read → acceptance unavailable', async () => {
    const base = m.listRunAudit.getMockImplementation()!;
    m.listRunAudit.mockImplementation(async (id, p) => {
      if (p?.category === 'acceptance_outcome_recorded') throw new Error('403');
      return base(id, p);
    });
    const n = await loadRunNarrative(RUN);
    expect(n.sections.acceptance.model).toBeNull();
    expect(n.sections.acceptance.notes[0].kind).toBe('read_failed');
  });

  it('a rejected approvals read → approvals unavailable', async () => {
    const base = m.listRunAudit.getMockImplementation()!;
    m.listRunAudit.mockImplementation(async (id, p) => {
      if (p?.category === 'approval_submitted') throw new Error('403');
      return base(id, p);
    });
    const n = await loadRunNarrative(RUN);
    expect(n.sections.approvals.model).toBeNull();
    expect(n.sections.approvals.notes[0].read).toBe('audit:approval_submitted');
  });

  it('merge: no entry of any category → an explicit not-merged model (merge: null), not a degrade', async () => {
    const n = await loadRunNarrative(RUN);
    expect(n.sections.merge).toEqual({ model: { merge: null, unavailable: [] }, notes: [] });
  });

  it('merge: one category rejecting is partial; all four rejecting is unavailable', async () => {
    audit.pr_merged = [entry('pr_merged', { pr_url: 'u', merger: 'octo', head_sha: 'abc' })];
    const base = m.listRunAudit.getMockImplementation()!;
    m.listRunAudit.mockImplementation(async (id, p) => {
      if (p?.category === 'merge_observation_recorded') throw new Error('403');
      return base(id, p);
    });
    let n = await loadRunNarrative(RUN);
    expect(n.sections.merge.model?.merge?.outcome?.kind).toBe('merged');
    expect(n.sections.merge.notes.map((x) => x.read)).toEqual(['audit:merge_observation_recorded']);

    m.listRunAudit.mockImplementation(async (id, p) => {
      if (
        [
          'pr_merged',
          'merge_verdict_recorded',
          'merge_observation_recorded',
          'pr_closed_without_merge',
        ].includes(p?.category ?? '')
      ) {
        throw new Error('403');
      }
      return base(id, p);
    });
    n = await loadRunNarrative(RUN);
    expect(n.sections.merge.model).toBeNull();
  });

  it('merge: a rejected read with no terminal outcome names the unreadable category', async () => {
    // pr_merged rejects while the other three return []. `readable > 0`, so
    // the section still has a model — but the merge event could be in the
    // read that failed, so the model must NOT let the render claim
    // 'Not merged': it names the unavailable category.
    const base = m.listRunAudit.getMockImplementation()!;
    m.listRunAudit.mockImplementation(async (id, p) => {
      if (p?.category === 'pr_merged') throw new Error('403');
      return base(id, p);
    });
    const n = await loadRunNarrative(RUN);
    expect(n.sections.merge.model).toEqual({ merge: null, unavailable: ['pr_merged'] });
    expect(n.sections.merge.notes.map((x) => x.read)).toEqual(['audit:pr_merged']);
  });

  it('paginates a category until next_cursor is null, and notes truncation at the page bound', async () => {
    const base = m.listRunAudit.getMockImplementation()!;
    let approvalPages = 0;
    m.listRunAudit.mockImplementation(async (id, p): Promise<PaginatedList<AuditEntry>> => {
      if (p?.category === 'approval_submitted') {
        approvalPages++;
        return {
          items: [entry('approval_submitted', { decision: 'approve' })],
          next_cursor: 'more',
        };
      }
      if (p?.category === 'pr_merged' && !p.cursor) {
        return { items: [entry('pr_merged', {})], next_cursor: 'c2' };
      }
      return base(id, p);
    });
    const n = await loadRunNarrative(RUN);
    expect(approvalPages).toBe(AUDIT_MAX_PAGES);
    expect(n.sections.approvals.model).toHaveLength(AUDIT_MAX_PAGES);
    expect(n.sections.approvals.notes).toEqual([
      expect.objectContaining({ kind: 'incomplete', read: 'audit:approval_submitted' }),
    ]);
    // pr_merged took two pages (cursor c2 → the base fixture page) and is NOT truncated.
    expect(m.listRunAudit).toHaveBeenCalledWith(
      RUN,
      expect.objectContaining({ category: 'pr_merged', cursor: 'c2' }),
    );
    expect(n.sections.merge.notes.filter((x) => x.read === 'audit:pr_merged')).toEqual([]);
  });
});
