import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, useLocation } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '@/App';
import { isDrivePlaneVerb } from '@/attention/decision-verbs';
import { gateFixtures, list, queue, serve, type Reply } from '@/test-api';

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

const emptyGate = {
  run_id: 'r1',
  open: [],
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
    unmatched_verdicts: [],
    post_review_commits: [],
    has_children: false,
  },
};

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
    '/v0/runs/r1/gate-view': emptyGate,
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

beforeEach(() => vi.stubEnv('TZ', 'UTC'));
afterEach(() => {
  vi.unstubAllEnvs();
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

  const gatePath = '/v0/runs/r1/gate-view';
  const changePath = '/v0/runs/r1/audit?limit=500&category=implement_reviewed';
  const planPath = '/v0/runs/r1/audit?limit=500&category=plan_reviewed';
  const wire = JSON.parse(
    readFileSync(resolve(__dirname, '../../../testdata/wire/gate_view.json'), 'utf8'),
  );
  const gate = { ...wire, run_id: 'r1', ...gateFixtures.concerns };
  const stageId = wire.review_history.rounds[0].stage_id;
  const [raised] = gateFixtures.concerns.open;
  const [fixed] = gateFixtures.concerns.settled;
  const finding = (note: string) => section('What reviewers found').getByText(note).closest('li')!;
  const reviewLink = 'Review in the record';
  const unknown = 'The review that raised this concern is unknown.';

  it('keeps recorded rounds beside the findings', async () => {
    const attention = JSON.parse(
      readFileSync(resolve(__dirname, '../../../testdata/wire/attention_list.json'), 'utf8'),
    );
    const item = attention.items.find((i: { kind: string }) => i.kind === 'review_gate');
    const { fetchMock } = open('/runs/r1', {
      '/v0/attention': { ...attention, items: [{ ...item, run_id: 'r1', stage_id: 's-review' }] },
      '/v0/runs/r1/stages': list(
        running[0],
        stage('implement', 'succeeded', { id: stageId }),
        running[2],
      ),
      [gatePath]: { ...gate, ...gateFixtures.checks, ...gateFixtures.cut },
      [changePath]: list(
        entry(
          25,
          'implement_reviewed',
          {
            reviewer_model: 'first',
            verdict: 'approve',
            concerns: [
              { severity: 'low', category: 'correctness', note: 'A search result is missing.' },
            ],
          },
          { stage_id: stageId },
        ),
        entry(
          29,
          'implement_reviewed',
          {
            reviewer_model: 'second',
            persona: 'security',
            verdict: 'reject',
            head_sha: 'wip',
            concerns: [{ severity: 'low', category: 'style', note: 'The label was unclear.' }],
          },
          { stage_id: stageId },
        ),
      ),
    });
    expect(await title()).toBe('Faster search');
    expect(rowTexts('One thing needs you')).toHaveLength(1);
    fireEvent.click(screen.getByRole('link', { name: 'See the evidence' }));
    await screen.findByRole('heading', { name: 'Evidence' });
    expect(
      fetchMock.mock.calls.map(([url]) => url).filter((url) => String(url).startsWith(gatePath)),
    ).toEqual([gatePath]);
    const page = screen.getByText('What reviewers found').closest('section')!;
    const one = within(page).getByRole('link', { name: 'Round one' });
    const two = within(page).getByRole('link', { name: 'Round two' });
    const first = one.closest('section')!;
    expect(one).toHaveAttribute('href', '/record/runs/r1/10');
    expect(two).toHaveAttribute('href', '/record/runs/r1/20');
    expect(finding(raised.note)).toAppearBefore(finding(fixed.note));
    expect(finding(fixed.note)).toAppearBefore(one);
    expect(one).toAppearBefore(two);
    expect(two).toAppearBefore(screen.getByText('The plan'));
    expect(within(first).getByRole('link', { name: 'first' }).closest('p')).toHaveTextContent(
      'approved. Version: wip tree wip. One concern.',
    );
    const late = within(first).getByRole('link', { name: 'second (security)' });
    expect(late).toHaveAttribute('href', '/record/runs/r1/29');
    expect(late.closest('p')).toHaveTextContent('rejected. Version: wip. One concern.');
    expect(within(finding(fixed.note)).getByRole('link', { name: reviewLink })).toHaveAttribute(
      'href',
      '/record/runs/r1/29',
    );
    expect(finding(fixed.note)).toHaveTextContent('Marked fixed');
    expect(finding(raised.note)).toHaveTextContent('The last page is empty.');
    expect(finding(raised.note)).not.toHaveTextContent('From the concern ledger');
    expect(first).toHaveTextContent('Changed files: at least four. Shown in full: at least two.');
    expect(page).toHaveTextContent('A review patch was cut short.');
    expect(page).toHaveTextContent('Reviewed head: compare.');
    expect(page).toHaveTextContent('Pushed head: published.');
    expect(page).toHaveTextContent('Version: extra.');
    expect(page).toHaveTextContent('published — the pull request was opened (first publication)');
    expect(page).toHaveTextContent('fix — a fix-up');
    expect(page).not.toHaveTextContent('A fix-up was pushed.');
    expect(within(page).getByText('Record 27')).toHaveAttribute('href', '/record/runs/r1/27');
    expect(page.querySelector('details details')).toBeNull();
    const summary = within(first).getByText('Files in round one', { selector: 'summary' });
    summary.focus();
    expect(summary).toHaveFocus();
    fireEvent.click(summary);
    expect(within(page).getByText('partial.go')).toBeVisible();
    expect(within(page).getByText('omitted.go')).toBeVisible();
    expect(within(first).getByText('Shown in part')).toAppearBefore(
      within(first).getByText('Left out'),
    );
    expect(page).not.toHaveTextContent(
      /Latest on the change|Reviewers raised no concerns|Both approved it/,
    );
  });

  it('shows each verdict once across overlapping, different-stage, gate-only and audit-only records', async () => {
    open('/runs/r1/evidence', {
      [gatePath]: { ...wire, run_id: 'r1' },
      [changePath]: list(
        entry(
          25,
          'implement_reviewed',
          {
            reviewer_model: 'first',
            persona: 'reader',
            verdict: 'approve',
            head_sha: 'supplemental',
            concerns: [low],
          },
          { stage_id: stageId },
        ),
        review(29, 'different stage', 'reject', [low, high]),
        entry(
          31,
          'implement_reviewed',
          { reviewer_model: 'unlinked', verdict: 'approve', concerns: [high] },
          { stage_id: stageId },
        ),
        entry(40, 'implement_reviewed', {
          reviewer_model: 'audit only',
          head_sha: 'separate',
          verdict: 'approve_with_concerns',
          concerns: [low],
        }),
      ),
    });
    await title();
    const reviews = section('What reviewers found');
    function result(name: string, sequence: number) {
      const link = reviews.getByRole('link', { name });
      expect(link).toHaveAttribute('href', '/record/runs/r1/' + sequence);
      return link.closest('p')!;
    }
    expect(result('first (reader)', 25)).toHaveTextContent(
      'Version: supplemental. File coverage for this version is unknown. One concern.',
    );
    expect(result('first', 26)).toHaveTextContent('approved. Version: compare head compare.');
    expect(result('first', 26)).not.toHaveTextContent(/concerns?/i);
    expect(result('second (security)', 29)).toHaveTextContent('rejected. Version: wip.');
    expect(result('second (security)', 29)).not.toHaveTextContent(/concerns?/i);
    expect(result('different stage', 29)).toHaveTextContent(
      'Version: unknown. The reason is unknown. Two concerns.',
    );
    expect(result('unlinked', 31)).toHaveTextContent(
      'Version: extra. No round number was recorded. One concern.',
    );
    expect(result('audit only', 40)).toHaveTextContent(
      'approved with concerns. Version: separate.',
    );
    expect(reviews.queryByText('Unknown reviewer')).toBeNull();
    expect(reviews.queryByText('Latest on the change')).toBeNull();
  });

  it('shows each verdict once for plan-only records without borrowing a change version', async () => {
    open('/runs/r1/evidence', {
      [planPath]: list(
        entry(7, 'plan_reviewed', {
          reviewer_model: 'planner',
          persona: 'architect',
          verdict: 'reject',
          concerns: [high],
          head_sha: 'irrelevant',
        }),
      ),
    });
    await title();
    const reviews = section('What reviewers found');
    expect(reviews.getByText('Plan reviews')).toBeVisible();
    const link = reviews.getByRole('link', { name: 'planner (architect)' });
    expect(link).toHaveAttribute('href', '/record/runs/r1/7');
    expect(link.closest('p')).toHaveTextContent('rejected. Plan revision unknown. One concern.');
    expect(reviews.getByText('No review of the change is recorded.')).toBeVisible();
    expect(reviews.queryByText(/irrelevant|Latest on the plan/)).toBeNull();
  });

  it('retains gate evidence without either audit', async () => {
    open('/runs/r1/evidence', {
      [changePath]: 403,
      [planPath]: 503,
      [gatePath]: { ...gate, open: [raised, raised], settled: [fixed, fixed] },
    });
    await title();
    const reviews = section('What reviewers found');
    expect(reviews.getByText('Round one')).toBeVisible();
    expect(reviews.getByText(/couldn't read the plan reviews/)).toBeVisible();
    expect(reviews.getByText(/couldn't read the change reviews/)).toBeVisible();
    const openRow = finding(raised.note);
    const settledRow = finding(fixed.note);
    expect(openRow).toAppearBefore(settledRow);
    expect(openRow).toHaveTextContent('From the concern ledger.');
    expect(openRow).toHaveTextContent('Reviewers disagree');
    expect(openRow).toHaveTextContent('The fix-up was superseded before it ran.');
    expect(within(openRow).getByRole('link', { name: reviewLink })).toHaveAttribute(
      'href',
      '/record/runs/r1/25',
    );
    expect(within(openRow).getByRole('link', { name: 'Fix-up attempt' })).toHaveAttribute(
      'href',
      '/record/runs/r1/26',
    );
    expect(within(openRow).getByRole('link', { name: 'Follow-up review' })).toHaveAttribute(
      'href',
      '/record/runs/r1/29',
    );
    expect(openRow).toHaveTextContent('confirmed. The last page loads.');
    expect(settledRow).toHaveTextContent('From the concern ledger.');
    expect(settledRow).toHaveTextContent('Marked fixed');
    expect(settledRow).toHaveTextContent('The label changed.');
    expect(settledRow).toHaveTextContent(unknown);
    expect(within(settledRow).queryByRole('link')).toBeNull();
  });

  it.each([
    ['absent', undefined],
    ['zero', 0],
    ['child only', 500],
    ['parent start', 10],
    ['different reviewer', 29],
    ['commit', 27],
  ])(
    'keeps a ledger origin unknown for a %s sequence even with later events',
    async (_, origin_review_sequence) => {
      open('/runs/r1/evidence', {
        [gatePath]: {
          ...gate,
          open: [{ ...raised, origin_review_sequence }],
          review_history: { ...gate.review_history, has_children: true },
        },
        [changePath]: 503,
        [planPath]: 503,
      });
      await title();
      const row = finding(raised.note);
      expect(row).toHaveTextContent(unknown);
      expect(within(row).queryByRole('link', { name: reviewLink })).toBeNull();
      expect(within(row).getByRole('link', { name: 'Fix-up attempt' })).toHaveAttribute(
        'href',
        '/record/runs/r1/26',
      );
      expect(within(row).getByRole('link', { name: 'Follow-up review' })).toHaveAttribute(
        'href',
        '/record/runs/r1/29',
      );
      expect(row).toAppearBefore(finding(fixed.note));
      expect(screen.getByText('See the child runs for their reviews.')).toBeVisible();
    },
  );

  it('links an audit-backed ledger origin only for a matching review kind and reviewer', async () => {
    open('/runs/r1/evidence', {
      [gatePath]: {
        ...emptyGate,
        open: [raised, { ...raised, id: 'plan', note: 'Plan item', stage_kind: 'plan' }],
      },
      [changePath]: list(review(25, 'first', 'reject', [])),
    });
    await title();
    expect(within(finding(raised.note)).getByRole('link', { name: reviewLink })).toHaveAttribute(
      'href',
      '/record/runs/r1/25',
    );
    expect(finding('Plan item')).toHaveTextContent(unknown);
    expect(finding(raised.note)).toAppearBefore(finding('Plan item'));
    expect(screen.queryByText('No review of the change is recorded.')).toBeNull();
  });

  it('keeps superseded findings with their reason, review and stable severity order', async () => {
    open('/runs/r1/evidence', {
      [changePath]: list(review(5, 'second', 'reject', [fixed, low])),
      [gatePath]: {
        ...emptyGate,
        open: [{ ...raised, origin_review_sequence: undefined }],
        settled: [{ ...fixed, state: 'superseded', state_reason: 'Replaced by a later plan.' }],
      },
    });
    await title();
    const summary = screen.getByText('Concerns that no longer apply (1)');
    fireEvent.click(summary);
    const row = finding(fixed.note);
    expect(row).toBeVisible();
    expect(row).toHaveTextContent('No longer applies');
    expect(row).toHaveTextContent('Replaced by a later plan.');
    expect(row).not.toHaveTextContent('From the concern ledger');
    expect(within(row).getByRole('link', { name: reviewLink })).toHaveAttribute(
      'href',
      '/record/runs/r1/5',
    );
    expect(finding(low.note)).toAppearBefore(finding(raised.note));
    expect(finding(raised.note)).toAppearBefore(row);
  });

  it('keeps lowered severity, unverified quotes and suggested patches with the matched concern', async () => {
    const unchanged = {
      ...low,
      id: 'plain',
      stage_kind: 'implement',
      origin_review_sequence: 25,
      reviewer_model: 'first',
      state: 'raised',
      has_suggested_patch: false,
      quote_unverified: false,
    };
    const noQuote = {
      ...unchanged,
      id: 'legacy',
      note: 'No quote',
      quote_unverified: undefined,
      has_suggested_patch: undefined,
    };
    open('/runs/r1/evidence', {
      [gatePath]: {
        ...gate,
        open: [{ ...raised, suggested_patch: 'hidden text' }, unchanged, noQuote],
      },
      [changePath]: list(
        entry(
          25,
          'implement_reviewed',
          {
            reviewer_model: 'first',
            verdict: 'approve',
            concerns: [raised, unchanged, noQuote].map(({ severity, category, note }) => ({
              severity,
              category,
              note,
            })),
          },
          { stage_id: stageId },
        ),
      ),
    });
    await title();
    const row = finding(raised.note);
    expect(row).toHaveTextContent('Low severity');
    expect(row).toHaveTextContent('Fishhawk lowered the severity from high to low.');
    expect(row).toHaveTextContent('Fishhawk could not verify the quoted passage.');
    expect(row).toHaveTextContent('The reviewer suggested a patch.');
    expect(row).not.toHaveTextContent(/hidden text|From the concern ledger/);
    expect(finding(fixed.note)).toHaveTextContent('lowered the severity from medium to low');
    expect(finding(fixed.note)).toHaveTextContent('could not verify the quoted passage');
    expect(finding(fixed.note)).not.toHaveTextContent('suggested a patch');
    for (const other of [unchanged, noQuote]) {
      expect(finding(other.note)).not.toHaveTextContent(/lowered|quoted passage|suggested a patch/);
    }
  });

  it('shows successful filing, the latest isolation and a complete suppression count', async () => {
    open('/runs/r1/evidence', { [gatePath]: { ...emptyGate, ...gateFixtures.checks } });
    await title();
    const page = screen.getByText('What reviewers found').closest('section')!;
    expect(page).toHaveTextContent('Live checks pending: two. Filed in #14300.');
    expect(page).toHaveTextContent('Latest isolation path: container. Worst isolation: container.');
    expect(page).toHaveTextContent('Suppressed secret matches: three.');
    expect(within(page).queryByRole('alert')).toBeNull();
  });

  it.each([
    ['failed', true, false, 'fallback', 'Fishhawk couldn’t file the live checks.'],
    ['incomplete', false, true, 'refused', 'Filing the live checks is incomplete.'],
  ])(
    'keeps %s filing, earlier isolation problems and incomplete counts visible once',
    async (_, filing_failed, filing_incomplete, worst_class, message) => {
      open('/runs/r1/evidence', {
        [gatePath]: {
          ...emptyGate,
          ...gateFixtures.problems,
          live_validation: {
            ...gateFixtures.checks.live_validation,
            filing_failed,
            filing_incomplete,
          },
          gate_isolation: { path: 'container', worst_class },
          diff_secrets_suppressed: {
            suppressed_hit_count: 3,
            suppressed: [{ rule_id: 'private rule' }],
          },
        },
      });
      await title();
      const page = screen.getByText('What reviewers found').closest('section')!;
      expect(page).toHaveTextContent(message);
      expect(page).toHaveTextContent('Live checks pending: two.');
      expect(page).not.toHaveTextContent(/Filed in|private rule/);
      expect(page).toHaveTextContent(
        'Latest isolation path: container. Worst isolation: ' + worst_class + '.',
      );
      expect(page).toHaveTextContent('Suppressed secret matches: at least three.');
      expect(
        within(page).getByText(/couldn't read the count of suppressed secret matches/),
      ).toBeVisible();
    },
  );

  it('does not treat absent check blocks as successes or hide an unreadable review source', async () => {
    open('/runs/r1/evidence', {
      [gatePath]: {
        ...emptyGate,
        review_history: {
          ...emptyGate.review_history,
          verdicts_status: 'unavailable',
          unavailable_sources: ['implement_reviewed'],
        },
        history_incomplete: true,
        history_gaps: ['implement_reviewed'],
      },
    });
    await title();
    const page = screen.getByText('What reviewers found').closest('section')!;
    expect(within(page).getByRole('alert')).toHaveTextContent(
      "Fishhawk couldn't read review verdicts. Reload the page to try again.",
    );
    expect(page).not.toHaveTextContent(
      /passed|live checks|cut short|versions match|no review of the change|raised no concerns/i,
    );
  });

  it('keeps each fix-up attempt and its destination with the right ledger row', async () => {
    const examples = [
      ['pushed', 'A fix-up was pushed.'],
      ['no_changes', 'The fix-up made no changes.'],
      ['recovered', 'The fix-up failed. Fishhawk restored the previous check.'],
      ['superseded', 'The fix-up was superseded before it ran.'],
      ['pending', 'The fix-up has no recorded outcome yet.'],
      ['future', 'The fix-up outcome is unknown.'],
    ];
    const fixups = examples.map(([outcome], i) => ({
      sequence: 50 + i,
      outcome,
      reason: 'Attempt ' + i,
      head_sha: i === 0 ? 'earlier' : undefined,
    }));
    open('/runs/r1/evidence', { [gatePath]: { ...gate, open: [{ ...raised, fixups }] } });
    await title();
    const row = finding(raised.note);
    const links = within(row).getAllByRole('link', { name: 'Fix-up attempt' });
    expect(links).toHaveLength(6);
    expect(within(row).getByRole('link', { name: 'Follow-up review' })).toAppearBefore(links[0]);
    examples.forEach(([, expected], i) => {
      expect(links[i]).toHaveAttribute('href', '/record/runs/r1/' + (50 + i));
      expect(links[i].closest('p')).toHaveTextContent(expected);
      expect(links[i].closest('p')).toHaveTextContent('Attempt ' + i);
    });
    expect(row).toHaveTextContent('A fix-up was pushed. earlier');
    expect(finding(fixed.note)).not.toHaveTextContent('Fix-up attempt');
    expect(screen.getAllByText('Fix-up attempt')).toHaveLength(6);
  });

  it('keeps paths inert in one disclosure and names a failed section without dropping the plan', async () => {
    open('/runs/r1/evidence', {
      [gatePath]: {
        ...emptyGate,
        review_diff_truncated: {
          ...gateFixtures.cut.review_diff_truncated,
          omitted_files: ['<img src=x>', 'javascript:alert(1)'],
        },
      },
      [changePath]: 503,
    });
    await title();
    const page = screen.getByText('What reviewers found').closest('section')!;
    fireEvent.click(within(page).getByText('Files in the cut patch'));
    expect(within(page).getByText('<img src=x>')).toBeVisible();
    expect(within(page).getByText('javascript:alert(1)')).toBeVisible();
    expect(page.querySelector('img, a, details details')).toBeNull();
    expect(within(page).getByRole('alert')).toHaveTextContent("couldn't read the change reviews");
    expect(screen.getByText('Index the titles.')).toBeVisible();
  });

  it('preserves an audit-only version without a gate and hides foreign history', async () => {
    open('/runs/r1/evidence', {
      [gatePath]: { ...gate, run_id: 'child' },
      [changePath]: list(
        entry(72, 'implement_reviewed', {
          reviewer_model: 'local',
          persona: 'reader',
          head_sha: 'own',
          verdict: 'approve_with_concerns',
          concerns: [low],
        }),
      ),
    });
    await title();
    const page = screen.getByText('What reviewers found').closest('section')!;
    const link = within(page).getByRole('link', { name: 'local (reader)' });
    expect(link).toHaveAttribute('href', '/record/runs/r1/72');
    expect(link.closest('p')).toHaveTextContent(
      'approved with concerns. Version: own. One concern.',
    );
    expect(page).not.toHaveTextContent(/wip|Round one|A search result is missing/);
    expect(within(page).getByRole('alert')).toHaveTextContent("couldn't read review evidence");
  });

  it('uses only the requested record for unversioned and unfamiliar audit results', async () => {
    open('/runs/r1/evidence', {
      '/v0/runs/r1': run({ id: 'another' }),
      [gatePath]: 503,
      [changePath]: list(
        entry(8, 'implement_reviewed', { verdict: 'future', concerns: [high] }),
        review(9, 'known', 'approve', []),
        entry(10, 'implement_reviewed', { verdict: 'reject' }, { run_id: 'child' }),
      ),
    });
    await title();
    const reviews = section('What reviewers found');
    const link = reviews.getByRole('link', { name: 'Unknown reviewer' });
    expect(link).toHaveAttribute('href', '/record/runs/r1/8');
    expect(link.closest('p')).toHaveTextContent('verdict unknown. Version: unknown. One concern.');
    expect(reviews.getByRole('link', { name: reviewLink })).toHaveAttribute(
      'href',
      '/record/runs/r1/8',
    );
    expect(reviews.getByRole('link', { name: 'known' }).closest('p')).toHaveTextContent(
      'approved. Version: unknown. No concerns.',
    );
    expect(reviews.queryByText(/rejected/)).toBeNull();
    expect(reviews.getByText(/One review verdict was unreadable/)).toBeVisible();
  });

  it('names all three unavailable reads once and keeps unrelated sections', async () => {
    open('/runs/r1/evidence', { [gatePath]: 503, [planPath]: 500, [changePath]: 'down' });
    await title();
    const reviews = section('What reviewers found');
    for (const source of ['review evidence', 'the plan reviews', 'the change reviews']) {
      expect(reviews.getByText(new RegExp("couldn't read " + source))).toBeVisible();
    }
    expect(reviews.queryByText(/No reviews|no concerns|status 50|Failed to fetch/i)).toBeNull();
    expect(screen.getByText('Index the titles.')).toBeVisible();
  });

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
    expect(screen.getByRole('link', { name: 'fable' }).closest('p')).toHaveTextContent(
      'fable — rejected. Version: unknown. The reason is unknown. Two concerns.',
    );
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
      "Fishhawk couldn't read review evidence. Reload the page to try again.",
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

describe('planning step', () => {
  const path = '/runs/r1/stages/s-plan';
  const listing = '/v0/stages/s-plan/artifacts';
  const audit = '/v0/runs/r1/audit?limit=500&category=plan_warnings&stage_id=s-plan';
  const warning = (text: string) =>
    list(entry(9, 'plan_warnings', { warnings: [text] }, { stage_id: 's-plan' }));
  const readOnly = () => {
    expect(document.querySelector('[data-decision-verb]')).toBeNull();
    expect(screen.queryByRole('textbox')).toBeNull();
    expect(screen.queryByRole('button', { name: /Approve|Reject/ })).toBeNull();
  };
  it('reads the selected detail, qualifications and one-click evidence without offering decisions', async () => {
    const model = {
      implement_model: 'builder',
      complexity_assessed: 'low',
      rationale: 'Isolated edits.',
    };
    const child = {
      scope_hint: 'Index.',
      predicted_runtime_minutes: 3,
      predicted_runtime_confidence: 'low',
    };
    const detail = planArtifact({
      summary: 'New index plan.',
      delivery: 'partial',
      remaining_scope: 'Index tags.',
      new_architectural_decision: {
        decision_summary: 'Use a cache.',
        rationale: 'Avoid scans.',
        related_adrs: ['ADR-101'],
      },
      decomposition: {
        rationale: 'Child budgets.',
        sub_plans: [
          {
            ...child,
            title: 'Write.',
            model_recommendation: { ...model, implement_model: 'writer' },
          },
          { ...child, title: 'Read.' },
        ],
      },
      model_recommendation: model,
      scope_removals: [{ path: 'old.ts', reason: 'Already gone.' }],
      verification: {
        ...planArtifact().content.verification,
        out_of_scope: ['<b>Tag removal</b>'],
        acceptance_criteria: [
          {
            id: 'L',
            statement: 'Live search.',
            skip_expected: true,
            expectation_basis: 'A fixture.',
            requires_live_validation: true,
            blocking: false,
          },
          { id: 'B', statement: 'Local search.' },
        ],
      },
    });
    const { fetchMock } = open(path, {
      [listing]: list({ ...detail, content: undefined }),
      '/v0/artifacts/a-plan': detail,
      [audit]: warning('Different revision.'),
    });
    expect(await screen.findByText('New index plan.')).toBeVisible();
    expect(await screen.findByText('Different revision.')).toBeVisible();
    for (const text of [
      /Latest warnings.*another revision/,
      /issue stays open/,
      'What remains, in the agent’s words',
      '“Index tags.”',
      /architectural decision proposed by the agent/,
      'Use a cache.',
      'Avoid scans.',
      /Related ADRs: ADR-101/,
      'Child runs (two)',
      'The agent writes, “Child budgets.”',
      'Write.',
      'Read.',
      /writer \(low complexity\)/,
      /builder \(low complexity\)/,
      'claude-code, opus',
      /expects acceptance checks to be skipped/,
      /Some checks need live validation/,
    ]) {
      expect(screen.getByText(text)).toBeVisible();
    }
    for (const [label, contents] of [
      ['Out of scope (one)', ['<b>Tag removal</b>']],
      ['Paths removed from scope (one)', ['old.ts', 'Already gone.']],
      [
        'Acceptance checks (two)',
        [
          'L · Advisory',
          'Live search.',
          'Expected to be skipped.',
          'Basis: A fixture.',
          'Requires live validation.',
          'B · Blocking',
          'Local search.',
        ],
      ],
    ] as const) {
      const toggle = screen.getByText(label);
      expect(toggle).toBeVisible();
      const details = toggle.closest('details')!;
      expect(details.open).toBe(false);
      fireEvent.click(toggle);
      for (const value of contents)
        expect(within(details).getByText(value, { exact: false })).toBeVisible();
    }
    expect(fetchMock.mock.calls.map(([url]) => url)).toContain('/v0/artifacts/a-plan');
    expect(document.querySelector('a[href^="javascript"]')).toBeNull();
    readOnly();
  });
  it('distinguishes proposed issue phases from child runs', async () => {
    open(path, {
      [listing]: list(
        planArtifact({
          split_proposal: {
            rationale: 'Separate changes.',
            phases: ['Expand', 'Contract'].map((title) => ({
              title,
              scope: planArtifact().content.scope,
            })),
          },
        }),
      ),
    });
    expect(await screen.findByText('Proposed issue phases (two)')).toBeVisible();
    expect(screen.getByText('The agent writes, “Separate changes.”')).toBeVisible();
    expect(screen.getByText('Expand').nextElementSibling).toHaveTextContent('Contract');
    expect(screen.queryByText(/Child runs/)).toBeNull();
    readOnly();
  });
  it('shows the split refusal and explicit acceptance omission beside a warning gap', async () => {
    open(path, {
      [listing]: list(
        planArtifact({
          irreducible: { rationale: 'Atomic edit.' },
          verification: {
            test_strategy: 'Test.',
            rollback_plan: 'Undo.',
            acceptance_surface: 'none',
          },
        }),
      ),
      [audit]: 500,
    });
    expect(await screen.findByText(/couldn't read all recorded warnings. Reload/)).toBeVisible();
    expect(screen.getByText('The agent says the change can’t be split')).toBeVisible();
    expect(screen.getByText('Atomic edit.')).toBeVisible();
    expect(screen.getByText(/Approval omits the acceptance step/)).toBeVisible();
    readOnly();
  });
  it.each([false, true])(
    'shows unsupported newest schema with older standard plan = %s',
    async (withOlder) => {
      const latest = {
        ...planArtifact({ summary: 'Wrong schema.' }),
        id: 'future',
        schema_version: 'v2',
        created_at: '2026-12-24T10:00:00.000001Z',
      };
      open(path, { [listing]: list(...(withOlder ? [planArtifact()] : []), latest) });
      expect(await screen.findByText(/can't show this plan/)).toBeVisible();
      expect(screen.queryByText(/hasn't written a plan|Index the titles|Wrong schema/)).toBeNull();
      readOnly();
    },
  );
  it('reports a blank ID on the newest plan without falling back', async () => {
    const latest = {
      ...planArtifact({ summary: 'Missing ID.' }),
      id: ' ',
      created_at: '2026-12-24T10:00:01Z',
    };
    open(path, { [listing]: list(planArtifact(), latest) });
    expect(await screen.findByText(/can't show this plan/)).toBeVisible();
    expect(screen.queryByText(/hasn't written a plan|Index the titles|Missing ID/)).toBeNull();
    readOnly();
  });
  it('reserves the empty state for no plan', async () => {
    open(path, { [listing]: list() });
    expect(await screen.findByText(/hasn't written a plan/)).toBeVisible();
    readOnly();
  });
  it.each([500, { ...planArtifact(), id: 'wrong' }])(
    'reports failed or mismatched detail %j',
    async (reply) => {
      open(path, {
        [listing]: list({ ...planArtifact(), content: undefined }),
        '/v0/artifacts/a-plan': reply,
      });
      expect(
        await screen.findByText(
          typeof reply === 'number' ? /plan didn't load/ : /can't show this plan/,
        ),
      ).toBeVisible();
      expect(screen.queryByText('Index the titles.')).toBeNull();
      readOnly();
    },
  );
  it('names incomplete evidence without false totals or reassuring defaults', async () => {
    open(path, {
      [listing]: list(
        planArtifact({
          scope: { files: [null] },
          risks_and_assumptions: [2],
          approach: null,
          verification: null,
          delivery: 'partial',
          model_recommendation: null,
          generated_by: { model: 3 },
          ticket_reference: { url: [], id: '42' },
        }),
      ),
      [audit]: warning('remaining_scope: stale'),
    });
    expect(await screen.findByText('remaining_scope: stale')).toBeVisible();
    const gap = screen.getByText(/couldn't read the whole plan/);
    expect(gap).not.toHaveTextContent(/Reload/);
    for (const label of [
      'files',
      'risks',
      'steps',
      'verification',
      'tests',
      'rollback',
      'remaining scope',
      'model recommendation',
    ])
      expect(gap).toHaveTextContent(label);
    expect(section('Files').getByText('Unknown')).toBeVisible();
    expect(section('Risks and assumptions').getByText('Unknown')).toBeVisible();
    expect(section('Where it came from').getAllByText('Unknown')).toHaveLength(2);
    expect(screen.queryByText(/What remains|The plan names none/)).toBeNull();
    readOnly();
  });
  it('clears old warnings on refresh and ignores late replies for a replaced plan', async () => {
    vi.useFakeTimers();
    const { fetchMock } = open(path, { [audit]: warning('Original warning.') });
    await act(() => vi.advanceTimersByTimeAsync(1));
    expect(screen.getByText('Original warning.')).toBeVisible();
    const original = fetchMock.getMockImplementation()!;
    const pending = Promise.withResolvers<Response>();
    let revision = 'second';
    fetchMock.mockImplementation(async (url, init) => {
      if (url === listing)
        return Response.json(list({ ...planArtifact({ summary: revision }), id: revision }));
      if (url === audit)
        return revision === 'second' ? pending.promise : Response.json(warning('Current warning.'));
      return original(url, init);
    });
    const refresh = () =>
      act(async () => {
        document.dispatchEvent(new Event('visibilitychange'));
      });
    await refresh();
    expect(screen.getByText('second')).toBeVisible();
    expect(screen.queryByText('Original warning.')).toBeNull();
    expect(screen.getByText('Loading recorded warnings…')).toBeVisible();
    revision = 'third';
    await refresh();
    expect(screen.getByText('third')).toBeVisible();
    expect(screen.getByText('Current warning.')).toBeVisible();
    await act(async () => pending.resolve(Response.json(warning('Late warning.'))));
    expect(screen.queryByText('Late warning.')).toBeNull();
    expect(screen.getByText('Current warning.')).toBeVisible();
    readOnly();
  });
});
