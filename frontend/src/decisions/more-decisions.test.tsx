import { fireEvent, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '@/App';
import { CSRF_COOKIE_NAME, CSRF_HEADER_NAME } from '@/api/client';
import type { AttentionItemKind } from '@/api/types';
import { DECISION_VERBS, isDrivePlaneVerb } from '@/attention/decision-verbs';
import { queue, serve } from '@/test-api';

/* Questions, incomplete changes, deploys and finished changes, from URL to request. */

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

function open(it: ReturnType<typeof item>, table = {}) {
  const fetchMock = serve({
    '/v0/auth/me': { github_login: 'sample' },
    '/v0/attention': queue([it]),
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

describe('a deploy or a finished change', () => {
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
    await title();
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
    expect(screen.getByRole('link', { name: 'Open the pull request' })).toHaveAttribute(
      'href',
      url,
    );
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
    expect(screen.getByRole('button', { name: 'Approve change' })).toBeDisabled();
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
    await title();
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
