import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, useLocation } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { App } from '@/App';
import { isDrivePlaneVerb } from '@/attention/decision-verbs';
import { list, queue, serve, type Reply } from '@/test-api';

/* The work, evidence, step and campaign pages, driven from URL to screen. */

const at = '2026-12-24T10:00:00Z';
const run = (over = {}) => ({
  id: 'r1',
  repo: 'acme/app',
  workflow_id: 'feature_change',
  workflow_sha: 'abc123',
  trigger_source: 'github_issue',
  trigger_ref: 'issue:42',
  state: 'running',
  retry_attempt: 0,
  max_retries_snapshot: 2,
  pull_request_url: 'https://github.com/acme/app/pull/7',
  issue_context: {
    title: 'Faster search',
    body: '',
    url: 'https://github.com/acme/app/issues/42',
    number: 42,
  },
  created_at: at,
  updated_at: at,
  ...over,
});
const stage = (type: string, state: string, over = {}) => ({
  id: `s-${type}`,
  run_id: 'r1',
  sequence: ['plan', 'implement', 'review', 'acceptance', 'deploy'].indexOf(type) + 1,
  type,
  executor: { kind: 'agent', ref: 'claude-code' },
  state,
  started_at: at,
  ended_at: null,
  failure_category: null,
  failure_reason: null,
  created_at: at,
  updated_at: at,
  ...over,
});
const entry = (sequence: number, category: string, payload: unknown, over = {}) => ({
  id: `e${sequence}`,
  sequence,
  run_id: 'r1',
  stage_id: null,
  ts: at,
  category,
  actor_kind: 'agent',
  actor_subject: 'claude-code',
  payload,
  prev_hash: null,
  entry_hash: 'a'.repeat(64),
  ...over,
});
const planArtifact = (over = {}) => ({
  id: 'a-plan',
  stage_id: 's-plan',
  kind: 'plan',
  schema_version: 'standard_v1',
  content_hash: 'h',
  created_at: at,
  content: {
    plan_version: 'standard_v1',
    ticket_reference: { type: 'github_issue', url: 'javascript:alert(1)', id: '42' },
    generated_by: { agent: 'claude-code', model: 'opus', timestamp: at },
    summary: 'Index the titles.',
    scope: {
      files: [
        { path: 'search.go', operation: 'create' },
        { path: 'old.go', operation: 'delete' },
      ],
    },
    approach: [{ step: 1, description: 'Write the index.' }],
    verification: {
      test_strategy: 'Unit tests.',
      rollback_plan: 'Revert it.',
      acceptance_criteria: [
        { id: 'ac1', statement: 'Search answers in a second' },
        { id: 'ac2', statement: 'Old links work' },
      ],
    },
    risks_and_assumptions: ['The index may grow.'],
    ...over,
  },
});

const running = [
  stage('plan', 'succeeded'),
  stage('implement', 'running'),
  stage('review', 'pending'),
];

function open(path: string, table: Record<string, Reply> = {}) {
  let where = '';
  function Where() {
    const { pathname, search, hash } = useLocation();
    where = pathname + search + hash;
    return null;
  }
  const fetchMock = serve({
    '/v0/auth/me': { github_login: 'sample' },
    '/v0/attention': queue(),
    '/v0/runs?': list(run()),
    '/v0/runs/r1': run(),
    '/v0/runs/r1/stages': list(...running),
    '/v0/runs/r1/audit': list(),
    '/v0/runs/r1/gate-view': {
      run_id: 'r1',
      open: [],
      settled: [],
      suppressed_relitigations: [],
      history_incomplete: false,
    },
    '/v0/stages/s-plan': stage('plan', 'succeeded'),
    '/v0/stages/s-plan/artifacts': list(planArtifact()),
    '/v0/stages/s-implement': stage('implement', 'running'),
    '/v0/stages/s-implement/artifacts': list(),
    ...table,
  });
  render(
    <MemoryRouter initialEntries={[path]}>
      <App />
      <Where />
    </MemoryRouter>,
  );
  return { fetchMock, where: () => where };
}
const title = async () => (await screen.findByRole('heading', { level: 1 })).textContent;
const section = (name: string) =>
  within(screen.getByRole('heading', { level: 2, name }).closest('section')!);
const rowTexts = (name: string) =>
  section(name)
    .getAllByRole('listitem')
    .map((li) => li.textContent);

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('work page', () => {
  it('names the work by its issue and shows each step in words', async () => {
    open('/runs/r1');
    expect(await title()).toBe('Faster search');
    expect(rowTexts('Steps')).toEqual([
      'PlanDone',
      'BuildBuilding',
      'CheckNot started',
      'MergeNot merged',
    ]);
    expect(screen.getByRole('link', { name: 'Pull request on GitHub' })).toHaveAttribute(
      'href',
      'https://github.com/acme/app/pull/7',
    );
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('says what failed, why, and lists the decision it needs', async () => {
    open('/runs/r1', {
      '/v0/runs/r1/stages': list(
        stage('plan', 'succeeded'),
        stage('implement', 'failed', { failure_category: 'B', failure_reason: '<b>max files</b>' }),
      ),
      '/v0/attention': queue([
        {
          id: 'd1',
          kind: 'plan_gate',
          priority: 1,
          run_id: 'r1',
          repo: 'acme/app',
          title: 'Faster search',
          context: {},
          detail_path: '/runs/r1',
        },
        {
          id: 'd2',
          kind: 'plan_gate',
          priority: 1,
          run_id: 'other',
          repo: 'acme/app',
          title: 'Other',
          context: {},
          detail_path: '/runs/other',
        },
      ]),
    });
    await title();
    const alert = screen.getByRole('alert');
    expect(alert).toHaveTextContent('Building failed. The work broke one of the rules.');
    expect(alert).toHaveTextContent('<b>max files</b>');
    expect(alert.querySelector('b')).toBeNull();
    expect(rowTexts('One thing needs you')).toHaveLength(1);
  });

  it('shows only the parked decision beside both inbox kinds', async () => {
    const mixed = JSON.parse(
      readFileSync(resolve(__dirname, '../../../testdata/wire/attention_list_mixed.json'), 'utf8'),
    );
    const plan = { ...mixed.items[0], run_id: 'r1', title: 'Faster search' };
    open('/runs/r1', {
      '/v0/attention': { ...mixed, items: [plan, ...mixed.items.slice(-2)] },
    });
    expect(await title()).toBe('Faster search');
    expect(rowTexts('One thing needs you')).toEqual([expect.stringContaining('Faster search')]);
    expect(screen.queryByText(/Release the migration|Escalation 2/)).toBeNull();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  describe('when the work was split', () => {
    const child = {
      id: 'd3',
      kind: 'scope_amendment',
      priority: 3,
      run_id: 'part',
      repo: 'acme/app',
      title: 'One part',
      context: {},
      detail_path: '/runs/part',
    };
    const split = {
      '/v0/runs/r1/stages': list(
        stage('plan', 'succeeded'),
        stage('implement', 'awaiting_children'),
      ),
      '/v0/attention': queue([child]),
    };

    it('lists what its parts need', async () => {
      open('/runs/r1', {
        ...split,
        '/v0/runs?': list(run(), run({ id: 'part', decomposed_from: 'r1' })),
      });
      await title();
      expect(rowTexts('One thing needs you')[0]).toContain('One part');
    });

    it('says so when its parts are unreadable', async () => {
      open('/runs/r1', { ...split, '/v0/runs?': 500 });
      await title();
      expect(screen.getByText(/a decision\s+may be missing here/)).toBeInTheDocument();
    });
  });

  it.each([
    ['a failed read', 503],
    ['an incomplete list', queue([], { truncated: true })],
  ])('never implies that nothing waits after %s', async (_, reply) => {
    open('/runs/r1', { '/v0/attention': reply });
    await title();
    expect(screen.getByRole('alert')).toHaveTextContent('a decision may be missing here');
  });

  it('calls the merge unknown when its record is unreadable', async () => {
    open('/runs/r1', {
      '/v0/runs/r1/audit?limit=1&category=pr_merged': 500,
      '/v0/runs/r1/audit': list(),
    });
    await title();
    expect(rowTexts('Steps').at(-1)).toBe('Merge! Unknown state');
  });

  it('shows a merge', async () => {
    open('/runs/r1', {
      '/v0/runs/r1/audit?limit=1&category=pr_merged': list(entry(9, 'pr_merged', {})),
    });
    await title();
    expect(screen.getByText('This has been merged.')).toBeInTheDocument();
  });

  it.each([
    ['running', 'Not merged'],
    ['cancelled', 'Closed without merging'],
  ])('reads a recorded close of %s work as "%s"', async (state, label) => {
    open('/runs/r1', {
      '/v0/runs/r1': run({ state }),
      '/v0/runs/r1/audit?limit=1&category=pr_closed_without_merge': list(
        entry(9, 'pr_closed_without_merge', {}),
      ),
    });
    await title();
    expect(rowTexts('Steps').at(-1)).toBe(`Merge${label}`);
  });

  it('keeps the page when only the steps fail', async () => {
    open('/runs/r1', { '/v0/runs/r1/stages': 500 });
    expect(await title()).toBe('Faster search');
    expect(screen.getByRole('alert')).toHaveTextContent("steps didn't load");
  });

  it('says when its data was true once checks start failing', async () => {
    vi.useFakeTimers();
    open('/runs/r1');
    await act(() => vi.advanceTimersByTimeAsync(10));
    vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new TypeError('Failed to fetch')));
    await act(() => vi.advanceTimersByTimeAsync(30_000));
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('Faster search');
    expect(screen.getByRole('alert')).toHaveTextContent("Fishhawk isn't answering");
  });

  it('reports a missing run instead of an empty page', async () => {
    open('/runs/r1', { '/v0/runs/r1': 404 });
    expect(await title()).toBe("Couldn't load this work");
  });

  it('offers no control that drives agents', async () => {
    open('/runs/r1');
    await title();
    for (const el of [...screen.getAllByRole('link'), ...screen.queryAllByRole('button')]) {
      expect(isDrivePlaneVerb(el.textContent ?? '')).toBe(false);
    }
  });
});

describe('published links', () => {
  it('sends ?entry=N to that entry in the record', async () => {
    const { where } = open('/runs/r1?entry=12#entry-12');
    await vi.waitFor(() => expect(where()).toBe('/record/runs/r1/12'));
  });

  it.each(['0', '-1', 'x', '1e3'])('ignores ?entry=%s', async (value) => {
    const { where } = open(`/runs/r1?entry=${value}`);
    expect(await title()).toBe('Faster search');
    expect(where()).toContain('/runs/r1');
  });

  it('opens the recorded entries for #audit', async () => {
    open('/runs/r1#audit');
    await title();
    await waitFor(() => expect(document.getElementById('audit')).toHaveAttribute('open'));
  });

  it('opens the work for a stage link that has no stage id', async () => {
    const { where } = open('/runs/r1/stages/#audit');
    expect(await title()).toBe('Faster search');
    expect(where()).toBe('/runs/r1#audit');
  });
});

describe('evidence page', () => {
  const review = (sequence: number, model: string, verdict: string, concerns: unknown[]) =>
    entry(
      sequence,
      'implement_reviewed',
      { reviewer_model: model, reviewer_kind: 'agent', verdict, concerns },
      { stage_id: 's-review' },
    );
  const low = { severity: 'low', category: 'style', note: 'Rename it.' };
  const high = { severity: 'high', category: 'bug', note: 'It loses rows.' };

  it('puts the most severe concern first and keeps one that was marked fixed', async () => {
    open('/runs/r1/evidence', {
      '/v0/runs/r1/audit?limit=500&category=implement_reviewed': list(
        review(5, 'fable', 'reject', [low, high]),
      ),
      '/v0/runs/r1/gate-view': {
        run_id: 'r1',
        open: [
          {
            id: 'c1',
            stage_kind: 'implement',
            origin_review_sequence: 5,
            reviewer_model: 'fable',
            severity: 'low',
            category: 'style',
            state: 'raised',
            note: 'Rename it.',
            has_suggested_patch: false,
          },
        ],
        settled: [
          {
            id: 'c2',
            stage_kind: 'implement',
            reviewer_model: 'fable',
            severity: 'high',
            category: 'bug',
            state: 'addressed',
            state_reason: 'confirmed by fable',
            note: 'It loses rows.',
          },
        ],
        suppressed_relitigations: [],
        history_incomplete: false,
      },
    });
    expect(await title()).toBe('Evidence');
    const items = rowTexts('What reviewers found');
    expect(items[0]).toMatch(/^High severityMarked fixedIt loses rows\..*confirmed by fable/);
    expect(items[1]).toMatch(/^Low severity! OpenRename it\./);
    expect(screen.getByText('fable rejected it with 2 concerns.')).toBeInTheDocument();
    expect(section('What reviewers found').getAllByRole('link')[0]).toHaveAttribute(
      'href',
      '/record/runs/r1/5',
    );
  });

  it('calls the state of every concern unknown when the ledger is unreadable', async () => {
    open('/runs/r1/evidence', {
      '/v0/runs/r1/audit?limit=500&category=implement_reviewed': list(
        review(5, 'fable', 'reject', [high]),
      ),
      '/v0/runs/r1/gate-view': 503,
    });
    await title();
    expect(rowTexts('What reviewers found')[0]).toContain('! Unknown state');
    expect(section('What reviewers found').getByRole('alert')).toHaveTextContent(
      'may not be the whole story',
    );
  });

  it('never says reviewers raised nothing when a review is unreadable', async () => {
    open('/runs/r1/evidence', {
      '/v0/runs/r1/audit?limit=500&category=implement_reviewed': list(
        review(5, 'fable', 'approve', []),
        entry(6, 'implement_reviewed', { verdict: 3 }),
      ),
    });
    await title();
    expect(screen.queryByText('Reviewers raised no concerns.')).toBeNull();
    expect(section('What reviewers found').getByRole('alert')).toBeInTheDocument();
  });

  it('separates files outside the plan from planned ones', async () => {
    open('/runs/r1/evidence', {
      '/v0/runs/r1/audit?limit=500&category=policy_evaluated': list(
        entry(4, 'policy_evaluated', {
          passed: true,
          diff: [
            { path: 'search.go', status: 'A' },
            { path: 'extra.go', status: 'M' },
          ],
        }),
      ),
    });
    await title();
    const files = section('Files');
    expect(
      files.getByRole('heading', { name: 'Changed, but not in the plan' }).nextSibling,
    ).toHaveTextContent('extra.go');
    expect(
      files.getByRole('heading', { name: 'In the plan, but not changed' }).nextSibling,
    ).toHaveTextContent('old.go');
    expect(files.getByText('Changed as planned (1)')).toBeInTheDocument();
  });

  it('lists failed checks first and never counts a missing one as passed', async () => {
    open('/runs/r1/evidence', {
      '/v0/runs/r1/audit?limit=500&category=acceptance_outcome_recorded': list(
        entry(8, 'acceptance_outcome_recorded', {
          verdict: 'failed',
          artifact_id: 'a-acc',
          criteria_passed: 0,
          criteria_failed: 1,
          criteria_total: 2,
        }),
      ),
      '/v0/artifacts/a-acc': {
        id: 'a-acc',
        stage_id: 's-acceptance',
        kind: 'acceptance',
        schema_version: null,
        content_hash: 'h',
        created_at: at,
        content: {
          verdict: 'failed',
          criteria: [{ id: 'ac2', result: 'failed', expected: '200', observed: '404' }],
        },
      },
    });
    await title();
    const [first, second] = rowTexts('Tests');
    expect(first).toMatch(/^Old links work✕ FailedExpected200What happened404/);
    expect(second).toBe('Search answers in a secondNo result yet');
  });

  it('names a failure that only repeated an earlier check', async () => {
    open('/runs/r1/evidence', {
      '/v0/runs/r1/audit?limit=500&category=acceptance_outcome_recorded': list(
        entry(8, 'acceptance_outcome_recorded', {
          verdict: 'failed',
          artifact_id: 'a-acc',
          criteria_passed: 5,
          criteria_total: 5,
          failed_scenario_ids: ['sign-in-again'],
        }),
      ),
    });
    await title();
    expect(screen.getByText(/The acceptance checks failed/)).toHaveTextContent('sign-in-again');
  });

  it('does not read a skipped rules check as a change that followed the plan', async () => {
    open('/runs/r1/evidence', {
      '/v0/runs/r1/audit?limit=500&category=policy_evaluated': list(
        entry(8, 'policy_evaluated', { diff: [], skip_reason: 'bundle_unreadable' }),
      ),
    });
    await title();
    expect(screen.queryByText('Every changed file was in the plan.')).toBeNull();
    expect(screen.getByText("The changed files aren't known yet.")).toBeInTheDocument();
  });

  it('says that nothing was checked instead of "0 of 0 passed"', async () => {
    open('/runs/r1/evidence', {
      '/v0/runs/r1/audit?limit=500&category=acceptance_outcome_recorded': list(
        entry(8, 'acceptance_outcome_recorded', {
          verdict: 'passed',
          artifact_id: 'a-acc',
          criteria_total: 0,
        }),
      ),
    });
    await title();
    expect(screen.getByText(/None of the plan's checks ran/)).toBeInTheDocument();
  });

  it('says who decided, and marks an agent that answered within its limits', async () => {
    open('/runs/r1/evidence', {
      '/v0/runs/r1/audit?limit=500&category=approval_submitted': list(
        entry(
          3,
          'approval_submitted',
          {
            decision: 'approve',
            approver: 'sam',
            delegated: 'may_approve',
            comment: 'Keep it small.',
          },
          { stage_id: 's-plan' },
        ),
      ),
    });
    await title();
    expect(rowTexts('Who decided')[0]).toMatch(
      /^sam approved the plan.*An agent answered within its limits\. “Keep it small\.”/,
    );
    expect(section('Who decided').getByText('Not merged.')).toBeInTheDocument();
  });

  it('calls the merge unknown when any merge read fails', async () => {
    open('/runs/r1/evidence', { '/v0/runs/r1/audit?limit=500&category=pr_merged': 500 });
    await title();
    expect(screen.getByText('Whether this was merged is unknown.')).toBeInTheDocument();
    expect(screen.queryByText('Not merged.')).toBeNull();
  });
});

describe('step page', () => {
  it('reads a plan as a document and never links an unsafe address', async () => {
    open('/runs/r1/stages/s-plan');
    expect(await title()).toBe('Planning');
    expect(await screen.findByText('Index the titles.')).toBeInTheDocument();
    expect(section('Risks and assumptions').getByText('The index may grow.')).toBeInTheDocument();
    expect(rowTexts('Files')).toEqual(['search.goNew', 'old.goDeleted']);
    expect(document.querySelector('a[href^="javascript"]')).toBeNull();
  });

  it('refuses to guess at a plan it cannot read', async () => {
    open('/runs/r1/stages/s-plan', {
      '/v0/stages/s-plan/artifacts': list(planArtifact({ plan_version: 'v9' })),
    });
    await title();
    expect(await screen.findByText(/can't show this plan/)).toBeInTheDocument();
  });

  const rules = (payload: unknown) => ({
    '/v0/runs/r1/audit?limit=500&category=policy_evaluated&stage_id=s-implement': list(
      entry(1, 'policy_evaluated', { passed: true }),
      entry(4, 'policy_evaluated', payload),
    ),
  });

  it.each([
    [
      { passed: true, diff: [{ path: 'a' }] },
      'The change kept to the rules. One file was checked.',
    ],
    [
      { passed: false, violations: [{ constraint: 'max_files_changed', detail: '9 of 5' }] },
      'The change broke one rule.',
    ],
    [{}, "The rules check didn't pass, and it recorded no reason."],
    [{ passed: true, skip_reason: 'no_diff_in_bundle' }, "The rules weren't checked."],
    [
      { passed: false, skip_reason: 'bundle_unreadable' },
      "The rules check failed because it couldn't run.",
    ],
  ])('reports the newest rules check %j', async (payload, text) => {
    open('/runs/r1/stages/s-implement', rules(payload));
    await title();
    expect(await screen.findByText(new RegExp(text.replace(/[.']/g, '.')))).toBeInTheDocument();
  });

  it('loads the log on request, with failures open and the rest folded', async () => {
    const lines = [
      {
        seq: 1,
        ts: 't',
        kind: 'manifest',
        data: { agent: 'claude-code', agent_failed: true, agent_failure_reason: 'out of memory' },
      },
      {
        seq: 2,
        ts: 't',
        kind: 'assistant',
        data: {
          type: 'assistant',
          message: {
            role: 'assistant',
            content: [
              { type: 'text', text: '<img src=x>' },
              { type: 'tool_use', id: 't1', name: 'Bash', input: { command: 'git status' } },
            ],
          },
        },
      },
      {
        seq: 3,
        ts: 't',
        kind: 'user',
        data: {
          type: 'user',
          message: {
            role: 'user',
            content: [
              {
                type: 'tool_result',
                tool_use_id: 't1',
                is_error: true,
                content: 'not a repository',
              },
            ],
          },
        },
      },
    ];
    const { fetchMock } = open('/runs/r1/stages/s-implement', {
      '/v0/stages/s-implement/trace': new Response(lines.map((l) => JSON.stringify(l)).join('\n')),
    });
    await title();
    const reads = () =>
      fetchMock.mock.calls.filter(([url]) => String(url).endsWith('/trace')).length;
    expect(reads()).toBe(0);
    fireEvent.click(screen.getByRole('button', { name: "Show the agent's log" }));
    expect(await screen.findByText('The agent failed. out of memory')).toBeInTheDocument();
    expect(screen.getByText('<img src=x>')).toBeInTheDocument();
    expect(screen.getByText('Bash: git status').closest('details')).not.toHaveAttribute('open');
    expect(screen.getByText('✕ The tool failed').closest('details')).toHaveAttribute('open');
  });

  it('says when there is no log', async () => {
    open('/runs/r1/stages/s-implement', { '/v0/stages/s-implement/trace': 404 });
    await title();
    fireEvent.click(screen.getByRole('button', { name: "Show the agent's log" }));
    expect(await screen.findByText(/hasn't uploaded a log/)).toBeInTheDocument();
  });

  it('never shows a GitHub check without a result as passed', async () => {
    open('/runs/r1/stages/s-review', {
      '/v0/stages/s-review': stage('review', 'running'),
      '/v0/stages/s-review/artifacts': list(),
      '/v0/stages/s-review/checks': {
        declared: ['unit', 'lint'],
        items: [{ name: 'unit', state: 'pass' }],
      },
    });
    await title();
    await screen.findByText('unit');
    expect(rowTexts('Checks on GitHub')).toEqual(['unitPassed', 'lint! No result yet']);
  });

  it('shows a kind of step it does not know', async () => {
    open('/runs/r1/stages/s-new', {
      '/v0/stages/s-new': stage('canary', 'resting', { id: 's-new' }),
      '/v0/stages/s-new/artifacts': list(),
    });
    expect(await title()).toBe('Step "canary"');
    expect(screen.getByText(/Unknown state/)).toBeInTheDocument();
  });
});

describe('campaign page', () => {
  const item = (n: number, state: string, over = {}) => ({
    id: `i${n}`,
    issue_ref: `issue:${n}`,
    depends_on: [],
    state,
    created_at: at,
    updated_at: at,
    ...over,
  });
  const status = (items: unknown[], over = {}) => ({
    campaign: {
      id: 'c1',
      repo: 'acme/app',
      epic_ref: 'issue:900',
      state: 'running',
      pause_policy: 'continue',
      created_at: at,
      updated_at: at,
    },
    items,
    rollup: {
      eligible: [],
      blocked: ['issue:2'],
      running: ['issue:3'],
      done: ['issue:1'],
      failed: [],
      cancelled: [],
      paused: [],
      replanning: [],
    },
    next_action: { action: 'wait' },
    ...over,
  });
  const awaiting = (host_dispatcher: unknown, kind = 'host_dispatcher') => ({
    awaiting: {
      kind,
      reason: 'host_dispatch',
      run_id: 'r1',
      stage_type: 'implement',
      next_step: 'x',
      host_dispatcher,
    },
  });

  describe.each(['/runs/r1', '/runs/r1/stages/s-plan', '/campaigns/c1'])(
    'inbox gaps leave parked work complete on %s',
    (path) => {
      const flags = { unavailable: false, page_cut: false, escalations_truncated: false };
      it.each([
        ['unavailable', { captain_inbox: { ...flags, unavailable: true } }, false],
        ['page cut', { captain_inbox: { ...flags, page_cut: true } }, false],
        ['overflow', { captain_inbox: { ...flags, escalations_truncated: true } }, false],
        ['parked truncation', { truncated: true }, true],
        ['parked degradation', { degraded: [{ reason: 'stage_read_failed', run_id: 'r1' }] }, true],
      ])('reports only parked gaps for %s', async (_, gap, missing) => {
        const plan = {
          id: 'd1',
          kind: 'plan_gate',
          priority: 1,
          run_id: 'r1',
          stage_id: 's-plan',
          repo: 'acme/app',
          title: 'Faster search',
          context: {},
          detail_path: '/runs/r1',
        };
        open(path, {
          '/v0/campaigns/c1/status': status([item(3, 'running', { run_id: 'r1' })]),
          '/v0/attention': queue([plan], gap),
        });
        expect(
          await screen.findByRole('link', { name: /Approve the plan for "Faster search"/ }),
        ).toHaveAttribute('href', '/decisions/d1');
        expect(!!screen.queryByText(/a decision\s+may be missing here/)).toBe(missing);
      });
    },
  );

  it('sums up progress and says what each piece waits for', async () => {
    open('/campaigns/c1', {
      '/v0/campaigns/c1/status': status([
        item(1, 'succeeded', { run_id: 'r1' }),
        item(2, 'blocked', { depends_on: ['issue:3'] }),
        item(3, 'running', { run_id: 'r3', ...awaiting({ state: 'stale', host: 'mini' }) }),
      ]),
    });
    expect(await title()).toBe('Epic #900');
    expect(
      screen.getByText(/One of three done, one in progress, one waiting for other work\./),
    ).toBeInTheDocument();
    expect(rowTexts('Pieces of work')).toEqual([
      'Issue #1Done',
      'Issue #2Waiting for other workAfter Issue #3',
      'Issue #3BuildingThe program that starts agents on mini has stopped reporting',
    ]);
  });

  it('shows a piece that waits for a person, and the decision itself', async () => {
    open('/campaigns/c1', {
      '/v0/campaigns/c1/status': status([
        item(3, 'running', { run_id: 'r1', ...awaiting(undefined, 'human') }),
      ]),
      '/v0/attention': queue([
        {
          id: 'd1',
          kind: 'plan_gate',
          priority: 1,
          run_id: 'r1',
          repo: 'acme/app',
          title: 'Faster search',
          context: {},
          detail_path: '/runs/r1',
        },
      ]),
    });
    await title();
    expect(rowTexts('Pieces of work')[0]).toBe('Issue #3Needs a person');
    expect(rowTexts('One thing needs you')[0]).toContain('Approve the plan for "Faster search"?');
  });

  it('states every action that stays with a person', async () => {
    const s = status([]);
    open('/campaigns/c1', {
      '/v0/campaigns/c1/status': {
        ...s,
        campaign: { ...s.campaign, operator_agent: { may_approve: 'reviews_clean' } },
      },
    });
    await title();
    expect(screen.getByText('An agent may, when: reviews_clean')).toBeInTheDocument();
    expect(screen.getAllByText('Only a person')).toHaveLength(4);
  });
});
