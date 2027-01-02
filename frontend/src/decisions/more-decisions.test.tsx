import { fireEvent, render, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '@/App';
import { CSRF_COOKIE_NAME, CSRF_HEADER_NAME } from '@/api/client';
import type { AttentionItemKind } from '@/api/types';
import { DECISION_VERBS, isDrivePlaneVerb } from '@/attention/decision-verbs';
import { gateFixtures, queue, serve } from '@/test-api';

/* Questions, incomplete changes, deploys and change approvals, from URL to request. */

const item = (kind: AttentionItemKind, context: unknown, over = {}) => ({
  id: 'd1',
  kind,
  priority: 1,
  run_id: 'r1',
  stage_id: 's1',
  repo: 'acme/app',
  title: 'Faster search',
  context,
  detail_path: '/runs/r1/stages/s1',
  since: '2026-12-26T10:00:00Z',
  ...over,
});
const questions = [
  { id: 'q1', question: 'Which language?', recommended_default: 'English' },
  { id: 'q2', question: 'Which limit?' },
];

const gateUrl = '/v0/runs/r1/gate-view';
const full = {
  status: 'recorded',
  sha: 'first-head',
  diff_mode: 'full',
  patch_rendered: true,
  truncated: false,
  inventory_best_effort: false,
  changed_file_count: 3,
  full_file_count: 3,
  partial_files: [],
  omitted_files: [],
};
function round(sequence = 10, count = 2, head = {}, over = {}) {
  return {
    sequence,
    stage_id: 'implementation',
    fixup_only: false,
    reviewed_head: { ...full, ...head },
    verdicts: Array.from({ length: count }, (_, i) => ({
      sequence: sequence + i + 1,
      stage_id: 'implementation',
      review_round_sequence: sequence,
      reviewer_model: 'model-' + i,
      verdict: 'approve',
    })),
    ...over,
  };
}
const gate = (review = {}, over = {}) => ({
  run_id: 'r1',
  open: [],
  settled: [],
  history_incomplete: false,
  review_history: {
    rounds_status: 'ok',
    verdicts_status: 'ok',
    commits_status: 'ok',
    children_status: 'ok',
    unavailable_sources: [],
    has_children: false,
    rounds: [round()],
    unmatched_verdicts: [],
    post_review_commits: [],
    ...review,
  },
  ...over,
});
function open(it: ReturnType<typeof item>, table = {}) {
  const fetchMock = serve({
    '/v0/auth/me': { github_login: 'sample' },
    '/v0/attention': queue([it]),
    [gateUrl]: gate(),
    '/v0/stages/s1': { id: 's1', state: 'awaiting_approval' },
    ...table,
  });
  render(
    <MemoryRouter initialEntries={['/decisions/d1']}>
      <App />
    </MemoryRouter>,
  );
  const posts = () => fetchMock.mock.calls.filter(([, init]) => init?.method === 'POST');
  return {
    posts,
    sent: () => ({ url: String(posts()[0][0]), body: JSON.parse(String(posts()[0][1]!.body)) }),
  };
}
const type = (label: string, value: string) =>
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
const press = (name: string) => fireEvent.click(screen.getByRole('button', { name }));
const title = async () => (await screen.findByRole('heading', { level: 1 })).textContent;

beforeEach(() => {
  document.cookie = `${CSRF_COOKIE_NAME}=token; Secure; Path=/`;
});
afterEach(() => vi.unstubAllGlobals());

describe('a question from an agent', () => {
  it('sends every answer, and only once all are given', async () => {
    const { posts, sent } = open(item('clarification', { questions }), {
      '/v0/stages/s1/clarification': { id: 's1', state: 'pending' },
    });
    expect(await title()).toBe('The agent has two questions');
    press('Use this suggestion');
    expect(screen.getByLabelText('Which language?')).toHaveValue('English');
    expect(screen.getByRole('button', { name: 'Send answers' })).toBeDisabled();
    type('Which limit?', ' 50 ');
    press('Send answers');
    expect(await screen.findByText('Sent your answers for "Faster search".')).toBeInTheDocument();
    expect(posts()).toHaveLength(1);
    expect(sent()).toEqual({
      url: '/v0/stages/s1/clarification',
      body: {
        answers: [
          { id: 'q1', answer: 'English' },
          { id: 'q2', answer: '50' },
        ],
      },
    });
    expect(new Headers(posts()[0][1]!.headers).get(CSRF_HEADER_NAME)).toBe('token');
  });

  it('never fills in the suggestion by itself', async () => {
    open(item('clarification', { questions }));
    await title();
    expect(screen.getByLabelText('Which language?')).toHaveValue('');
  });

  it('offers nothing when the questions are unreadable', async () => {
    open(item('clarification', {}));
    expect(await title()).toBe("This can't be answered here");
    expect(document.querySelector('[data-decision-verb]')).toBeNull();
  });
});

describe('an incomplete change', () => {
  it('accepts it only with a stated check', async () => {
    const { sent } = open(item('scope_completeness', { missing_paths: ['docs/a.md'] }), {
      '/v0/runs/r1/scope-completeness/decision': { decision: 'exempt' },
    });
    expect(await title()).toBe('Accept this change as it is?');
    expect(screen.getByRole('button', { name: 'Accept as it is' })).toBeDisabled();
    expect(screen.queryByRole('button', { name: /Allow/ })).toBeNull();
    type('What did you check?', 'The docs moved.');
    press('Accept as it is');
    await screen.findByText('Accepted the change for "Faster search".');
    expect(sent().body).toEqual({ decision: 'exempt', reason: 'The docs moved.' });
  });

  it("doesn't offer to accept a change that can't build, and allows every file it needs", async () => {
    const { sent } = open(item('scope_completeness', { build_required_paths: ['a.go', 'b.go'] }), {
      '/v0/runs/r1/scope-completeness/decision': { decision: 'amend' },
    });
    await title();
    expect(screen.queryByRole('button', { name: /Accept/ })).toBeNull();
    type('What did you check?', 'Both are generated.');
    press('Allow these files');
    await screen.findByText('Allowed more files for "Faster search".');
    expect(sent().body).toEqual({
      decision: 'amend',
      reason: 'Both are generated.',
      paths: [
        { path: 'a.go', operation: 'modify' },
        { path: 'b.go', operation: 'modify' },
      ],
    });
  });

  it('offers nothing when what is missing is unknown', async () => {
    open(item('scope_completeness', {}));
    expect(await title()).toBe("This can't be answered here");
  });
});

describe('a deploy or a change', () => {
  const waiting = { '/v0/stages/s1': { id: 's1', state: 'awaiting_deploy_approval' } };

  it('approves a deploy and says that its target is unknown', async () => {
    const { sent } = open(item('deploy_approval', { stage_kind: 'deploy' }), {
      ...waiting,
      '/v0/stages/s1/approvals': { id: 's1', state: 'awaiting_deployment' },
    });
    expect(await title()).toBe('Approve this deploy?');
    expect(screen.getByText(/which environment or version/)).toBeInTheDocument();
    press('Approve deploy');
    await screen.findByText('Approved the deploy for "Faster search".');
    expect(sent()).toEqual({ url: '/v0/stages/s1/approvals', body: { decision: 'approve' } });
  });

  it('needs a reason to reject', async () => {
    const { sent } = open(item('deploy_approval', {}), {
      ...waiting,
      '/v0/stages/s1/approvals': { id: 's1', state: 'failed' },
    });
    await title();
    expect(screen.getByRole('button', { name: 'Reject deploy' })).toBeDisabled();
    type('Comment', 'Not on a Friday.');
    press('Reject deploy');
    await screen.findByText('Rejected the deploy for "Faster search".');
    expect(sent().body).toEqual({ decision: 'reject', comment: 'Not on a Friday.' });
  });

  it('says when an approval is not the last one needed', async () => {
    open(item('review_gate', { stage_kind: 'implement' }), {
      '/v0/stages/s1/approvals': { id: 's1', state: 'awaiting_approval' },
    });
    await screen.findByRole('button', { name: 'Approve change' });
    press('Approve change');
    expect(await screen.findByText(/It still needs more\./)).toBeInTheDocument();
  });

  it('offers nothing once the step has moved on', async () => {
    open(item('deploy_approval', {}));
    expect(await title()).toBe("This can't be answered here");
  });

  it('sends the review of a pull request to GitHub', async () => {
    const url = 'https://github.com/acme/app/pull/7';
    open(item('review_gate', { stage_kind: 'review', pull_request_url: url }));
    expect(await title()).toBe('Review this change on GitHub');
    const handoff = await screen.findByRole('link', { name: 'Open the pull request' });
    expect(handoff).toHaveAttribute('href', url);
    expect(screen.getByText('The change is for ‘Faster search’.')).toBeVisible();
    expect(screen.queryByText(/is finished|no concern is open/)).toBeNull();
    expect(
      screen.getByText('Reviewers').compareDocumentPosition(handoff) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(
      handoff.compareDocumentPosition(screen.getByText('See all the evidence')) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(document.querySelector('[data-decision-verb]')).toBeNull();
  });
});

describe('a review step', () => {
  const change = { '/v0/stages/s1': { id: 's1', state: 'awaiting_approval' } };

  it('is answered here when the server says so, and says what was checked', async () => {
    const { sent } = open(item('review_gate', { stage_kind: 'review', answered_on: 'fishhawk' }), {
      ...change,
      '/v0/stages/s1/approvals': { id: 's1', state: 'succeeded' },
    });
    expect(await title()).toBe('Approve this change?');
    expect(await screen.findByRole('button', { name: 'Approve change' })).toBeDisabled();
    fireEvent.change(screen.getByLabelText('What did you check?'), { target: { value: 'All.' } });
    press('Approve change');
    await screen.findByText(/^Approved the change/);
    expect(sent().body).toEqual({ decision: 'approve', comment: 'All.' });
  });
});

describe('every new screen', () => {
  it.each([
    item('clarification', { questions }),
    item('scope_completeness', { missing_paths: ['a'] }),
    item('review_gate', { stage_kind: 'implement' }),
  ])('offers only its declared answers: $kind', async (it) => {
    open(it);
    await screen.findAllByRole('button');
    const verbs = [...document.querySelectorAll('[data-decision-verb]')].map((el) =>
      el.getAttribute('data-decision-verb'),
    );
    expect(verbs.length).toBeGreaterThan(0);
    for (const verb of verbs) expect(DECISION_VERBS[it.kind]).toContain(verb);
    for (const el of screen.getAllByRole('button')) {
      expect(isDrivePlaneVerb(el.textContent ?? '')).toBe(false);
    }
  });
});

describe('what reviewers read before approval', () => {
  const fact = (label: string) => screen.getByText(label).nextElementSibling!;
  const latest =
    'Both approved the latest recorded version and were shown all three changed files in full.';
  const live = "Fishhawk hasn't checked the live branch.";
  async function show(view: unknown) {
    const opened = open(item('review_gate', { stage_kind: 'implement' }), { [gateUrl]: view });
    const approve = await screen.findByRole('button', { name: 'Approve change' });
    expect(approve).toBeEnabled();
    expect(screen.getByRole('heading', { level: 1 }).textContent).toBe('Approve this change?');
    expect(screen.getByText('The change is for ‘Faster search’.')).toBeVisible();
    expect(screen.queryByText(/is finished|no concern is open/)).toBeNull();
    expect(
      fact('Reviewers').compareDocumentPosition(approve) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(opened.posts()).toEqual([]);
    return opened;
  }
  it.each([
    [
      1,
      'The reviewer approved the latest recorded version and was shown all three changed files in full.',
    ],
    [2, latest],
    [
      3,
      'All three reviewers approved the latest recorded version and were shown all three changed files in full.',
    ],
  ] as const)('names all %i reviewers and the full inventory', async (count, expected) => {
    await show(gate({ rounds: [round(10, count)] }));
    expect(screen.queryByText('Biggest risk')).toBeNull();
    expect(fact('Not checked').textContent).toBe(live);
    expect(fact('Reviewers').textContent).toBe(expected);
    expect(screen.queryByText(/model-|first-head/)).toBeNull();
  });
  it('shows the most severe open change risk with a readable note', async () => {
    const low = gateFixtures.concerns.open[0];
    await show(
      gate(
        {},
        {
          open: [
            low,
            { ...low, id: 'plan', stage_kind: 'plan', severity: 'critical', note: 'Plan risk.' },
            { ...low, id: 'empty', severity: 'critical', note: '  ' },
            { ...low, id: 'high', severity: 'high', note: 'Results can disappear.' },
          ],
        },
      ),
    );
    expect(fact('Biggest risk').textContent).toBe('Results can disappear.');
    expect(screen.queryByText(/Plan risk|A search result is missing/)).toBeNull();
  });
  it('does not promise full coverage without a complete inventory', async () => {
    await show(gate({ rounds: [round(10, 2, { partial_files: undefined })] }));
    expect(fact('Reviewers').textContent).toBe('Both approved the latest recorded version.');
    expect(fact('Not checked')).toHaveTextContent('File coverage in round one is unknown.');
  });
  it.each([
    ['reject', 'One rejected it.'],
    ['approve_with_concerns', 'One approved it with concerns.'],
  ])('names a %s beside two approvals', async (verdict, expected) => {
    const r = round(10, 3);
    r.verdicts[2].verdict = verdict;
    await show(gate({ rounds: [r] }));
    expect(fact('Reviewers').textContent).toBe(
      'Two approved the latest recorded version. ' + expected,
    );
  });
  it.each([1, 2])(
    'names only a shared earlier full round (%i earlier reviewers)',
    async (count) => {
      await show(
        gate({
          rounds: [round(10, count), round(20, 2, { sha: 'second-head' }, { fixup_only: true })],
        }),
      );
      expect(fact('Reviewers').textContent).toBe(
        'Both approved the fix-up in round two.' +
          (count === 2 ? ' They read the whole change in round one.' : ''),
      );
      expect(fact('Not checked')).toHaveTextContent('Reviewers read only the fix-up in round two.');
    },
  );
  it('names each group by round when the versions differ', async () => {
    await show(gate({ rounds: [round(), round(20, 1, { sha: 'new' })] }));
    expect(fact('Reviewers')).toHaveTextContent('One approved the version in round one.');
    expect(fact('Reviewers')).toHaveTextContent('One approved the version in round two.');
  });
  it.each([
    [['fixup'], 'one fix-up'],
    [['fixup', 'base_merge'], 'one fix-up and one merge of main'],
  ] as const)(
    'counts %j before the buttons and keeps the list one step away',
    async (kinds, words) => {
      const post_review_commits = kinds.map((kind, i) => ({
        sha: 'commit-' + i,
        kind,
        initial_publication: false,
        records: [],
      }));
      await show(gate({ post_review_commits }));
      expect(fact('Not checked').textContent).toBe(live);
      expect(fact('Reviewers').textContent).toBe('Both approved an earlier version.');
      const changes = within(fact('Recorded changes'));
      expect(changes.getByText(`Fishhawk recorded ${words} after that review.`)).toBeVisible();
      const summary = changes.getByText('Recorded commits');
      expect(summary.tagName).toBe('SUMMARY');
      expect(summary.closest('details')?.open).toBe(false);
      fireEvent.click(summary);
      expect(changes.getAllByRole('listitem').map((li) => li.textContent)).toEqual(
        kinds.map(
          (kind, i) => `commit-${i} — ${kind === 'fixup' ? 'a fix-up' : 'main was merged in'}`,
        ),
      );
    },
  );
  it('keeps publication neutral for a child with no pull request', async () => {
    await show(
      gate({
        post_review_commits: [
          { sha: 'child', kind: 'other', initial_publication: true, records: [] },
        ],
      }),
    );
    expect(fact('Reviewers').textContent).toBe(latest);
    expect(screen.queryByText('Recorded changes')).toBeNull();
  });
  it('qualifies earlier approvals in different rounds before another version', async () => {
    const second = round(20, 2);
    second.verdicts.shift();
    await show(gate({ rounds: [round(10, 1), second, round(30, 0, { sha: 'new' })] }));
    expect(fact('Reviewers').textContent).toBe('Both approved an earlier version.');
  });
  it.each([false, true])('keeps the file gaps with a later full round = %s', async (later) => {
    const partial = '<em>one.go</em>';
    const first = round(10, 2, {
      partial_files: [partial],
      omitted_files: ['b.go', 'a.go'],
      full_file_count: 0,
      truncated: true,
    });
    await show(gate({ rounds: later ? [first, round(20)] : [first] }));
    const unchecked = within(fact('Not checked'));
    const warning = unchecked.getByText(/In round one/);
    expect(warning.textContent).toBe(
      'In round one, three files were not fully shown to reviewers.' +
        (later ? " Fishhawk doesn't judge whether later reviews covered them." : '') +
        ' The patch was cut short in round one.',
    );
    expect(fact('Reviewers').textContent).toBe(
      later ? latest : 'Both approved the latest recorded version.',
    );
    const summary = unchecked.getByText('Files in round one');
    expect(summary.tagName).toBe('SUMMARY');
    expect(summary.closest('details')?.open).toBe(false);
    summary.focus();
    expect(summary).toHaveFocus();
    fireEvent.click(summary);
    expect(unchecked.getByText('Shown in part')).toBeVisible();
    expect(unchecked.getByText('Left out')).toBeVisible();
    expect(unchecked.getAllByRole('listitem').map((li) => li.textContent)).toEqual([
      partial,
      'b.go',
      'a.go',
    ]);
    expect(fact('Not checked').querySelector('em')).toBeNull();
  });

  it.each([gate(), 503])(
    'keeps the local rejection reason and duplicate rules (%#)',
    async (view) => {
      const { sent, posts } = open(item('review_gate', { stage_kind: 'implement' }), {
        [gateUrl]: view,
        '/v0/stages/s1/approvals': { duplicate_submission: true, prior_decision: 'approve' },
      });
      expect(await screen.findByRole('button', { name: 'Reject change' })).toBeDisabled();
      type('Comment', '   ');
      expect(screen.getByRole('button', { name: 'Reject change' })).toBeDisabled();
      type('Comment', '  Fix the test. ');
      press('Reject change');
      await screen.findByText(/You already approved this change/);
      expect(posts()).toHaveLength(1);
      expect(sent()).toEqual({
        url: '/v0/stages/s1/approvals',
        body: { decision: 'reject', comment: 'Fix the test.' },
      });
      expect(new Headers(posts()[0][1]!.headers).get(CSRF_HEADER_NAME)).toBe('token');
      expect(screen.queryByRole('button')).toBeNull();
    },
  );
  it('still requires a review reason on a failed gate read and keeps it on refusal', async () => {
    const { sent } = open(item('review_gate', { stage_kind: 'review', answered_on: 'fishhawk' }), {
      [gateUrl]: 503,
      '/v0/stages/s1/approvals': 403,
    });
    expect(await screen.findByRole('button', { name: 'Approve change' })).toBeDisabled();
    expect(screen.getByText(/couldn't read review evidence/)).toBeVisible();
    type('What did you check?', 'Ran the tests.');
    press('Approve change');
    await screen.findByText(/Your answer was not recorded/);
    expect(screen.getByLabelText('What did you check?')).toHaveValue('Ran the tests.');
    expect(sent().body).toEqual({ decision: 'approve', comment: 'Ran the tests.' });
  });
  it('keeps the GitHub handoff external even without a URL or gate read', async () => {
    const { posts } = open(
      item('review_gate', { stage_kind: 'implement', answered_on: 'github' }),
      { [gateUrl]: 503 },
    );
    const absent = await screen.findByText(/no pull request on record/);
    expect(screen.getByText("Fishhawk hasn't checked the live branch.")).toBeVisible();
    expect(
      screen.getByText('Reviewers').compareDocumentPosition(absent) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(screen.getByRole('link', { name: 'See all the evidence' })).toHaveAttribute(
      'href',
      '/runs/r1/evidence',
    );
    expect(screen.queryByRole('button')).toBeNull();
    expect(screen.queryByRole('textbox')).toBeNull();
    expect(posts()).toEqual([]);
  });
});
