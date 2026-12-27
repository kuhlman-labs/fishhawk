import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '@/App';
import { list, queue } from '@/test-api';
import { parseRequestPath, requestPath } from './request-path';

/* A question or task for the captain, driven from URL to POST. */

const ask = (over = {}) => ({
  reference: 'acme/app D7',
  repository: 'acme/app',
  id: 'D7',
  kind: 'decision',
  state: 'open',
  stale: false,
  raised_by: 'github:octo',
  raised_by_actor_kind: 'agent',
  raised_at: '2026-12-26T10:00:00Z',
  question: 'Keep the old <b>export</b> page?',
  options: [
    { key: 'A', label: 'Remove it', recommended: true },
    { key: 'B', label: 'Keep it' },
  ],
  blocks: [
    { kind: 'run', ref: 'r1' },
    { kind: 'issue', ref: '42' },
  ],
  detail: 'Nobody opened it this month.',
  seat_label: { value: 'coordinator', self_declared: true },
  ...over,
});
const task = (over = {}) =>
  ask({
    id: 'A3',
    kind: 'action',
    question: undefined,
    options: undefined,
    step: 'Restart it',
    command: 'make restart',
    ...over,
  });

function open(
  request: ReturnType<typeof ask>,
  reply = new Response('{}', { status: 200 }),
  path = `/requests/acme/app/${request.id}`,
) {
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (init?.method === 'POST') return reply.clone();
    const body = url.startsWith('/v0/auth/me')
      ? { github_login: 'sample' }
      : url.startsWith('/v0/captain-requests/')
        ? request
        : url.startsWith('/v0/attention')
          ? queue()
          : { ...list(), shipped: [], degraded: [], truncated: false };
    return new Response(JSON.stringify(body), { status: 200 });
  });
  vi.stubGlobal('fetch', fetchMock);
  render(
    <MemoryRouter initialEntries={[path]}>
      <App />
    </MemoryRouter>,
  );
  const posts = () => fetchMock.mock.calls.filter(([, init]) => init?.method === 'POST');
  const sent = () => ({
    url: String(posts()[0][0]),
    headers: posts()[0][1]!.headers as Record<string, string>,
    body: JSON.parse(String(posts()[0][1]!.body)) as unknown,
  });
  return { posts, sent };
}
const title = async () => (await screen.findByRole('heading', { level: 1 })).textContent;
const button = (name: string) => screen.getByRole('button', { name });
const type = (label: string, value: string) =>
  fireEvent.change(screen.getByLabelText(label), { target: { value } });

beforeEach(() => {
  document.cookie = '__Host-csrf=tok; Secure; Path=/';
});
afterEach(() => vi.unstubAllGlobals());

describe('a question for the captain', () => {
  it('shows the question as text, who asks and what it holds up', async () => {
    open(ask());
    expect(await title()).toBe('Keep the old <b>export</b> page?');
    expect(screen.getByText(/octo asks the captain, and calls itself "coordinator"/)).toBeVisible();
    expect(screen.getByRole('link', { name: 'A piece of work' })).toHaveAttribute(
      'href',
      '/runs/r1',
    );
    expect(screen.getByText('Issue #42')).toBeInTheDocument();
    expect(screen.getByLabelText(/Remove it/)).not.toBeChecked();
    expect(button('Send answer')).toBeDisabled();
  });

  it('sends the chosen answer once, marked as confirmed here', async () => {
    const { posts, sent } = open(ask());
    await title();
    fireEvent.click(screen.getByLabelText('Keep it'));
    fireEvent.click(button('Send answer'));
    fireEvent.click(button('Send answer'));
    expect(await screen.findByText('Sent your answer to D7.')).toBeInTheDocument();
    expect(posts()).toHaveLength(1);
    expect(sent()).toMatchObject({
      url: '/v0/captain-requests/D7/answer?repository=acme%2Fapp',
      body: { choice: 'B' },
      headers: { 'X-Fishhawk-Confirmation': 'web_ui', 'X-CSRF-Token': 'tok' },
    });
  });

  it('needs the words of an answer of your own', async () => {
    const { sent } = open(ask());
    await title();
    fireEvent.click(screen.getByLabelText('Something else'));
    expect(button('Send answer')).toBeDisabled();
    type('What instead?', ' Hide it. ');
    type('Reason (optional)', 'Cheaper');
    fireEvent.click(button('Send answer'));
    await screen.findByText('Sent your answer to D7.');
    expect(sent().body).toEqual({ choice: 'other', text: 'Hide it.', reason: 'Cheaper' });
  });

  it('offers no second answer when it is closed', async () => {
    open(
      ask(),
      new Response(JSON.stringify({ error: { code: 'captain_request_closed', message: 'x' } }), {
        status: 409,
      }),
    );
    await title();
    fireEvent.click(screen.getByLabelText('Keep it'));
    fireEvent.click(button('Send answer'));
    expect(await screen.findByRole('alert')).toHaveTextContent('This is no longer open.');
    expect(screen.queryByRole('button')).toBeNull();
  });

  it('is dismissed only with a reason and a note', async () => {
    const { sent } = open(ask());
    await title();
    fireEvent.click(screen.getByText("This doesn't need an answer"));
    type('Why not?', 'moot');
    expect(button('Dismiss')).toBeDisabled();
    type('Note for the record', 'Already gone.');
    fireEvent.click(button('Dismiss'));
    await screen.findByText('Dismissed D7.');
    expect(sent()).toMatchObject({
      url: '/v0/captain-requests/D7/dismiss?repository=acme%2Fapp',
      body: { reason: 'moot', note: 'Already gone.' },
    });
  });

  it('opens a request of a repository with more than two parts', async () => {
    const path = requestPath('group/team/app', 'D7');
    expect(path).toBe('/requests/group/team/app/D7');
    expect(parseRequestPath('group/team/app/D7')).toEqual({
      repository: 'group/team/app',
      id: 'D7',
    });
    const { sent } = open(ask({ repository: 'group/team/app' }), undefined, path);
    await title();
    fireEvent.click(screen.getByLabelText('Keep it'));
    fireEvent.click(button('Send answer'));
    await screen.findByText('Sent your answer to D7.');
    expect(sent().url).toContain('repository=group%2Fteam%2Fapp');
  });

  it('asks for shorter text instead of sending what the server refuses', async () => {
    open(ask());
    await title();
    fireEvent.click(screen.getByLabelText('Keep it'));
    type('Reason (optional)', 'x'.repeat(501));
    expect(button('Send answer')).toBeDisabled();
    expect(screen.getByText('Shorten your text to 500 characters.')).toBeVisible();
  });

  it('says so when it was already answered', async () => {
    open(ask({ state: 'answered' }));
    expect(await title()).toBe("This isn't waiting for an answer");
    expect(screen.queryByRole('button')).toBeNull();
  });
});

describe('a task for the captain', () => {
  it('shows the command without running it, and records that it is done', async () => {
    const { sent } = open(task());
    expect(await title()).toBe('Restart it');
    expect(screen.getByText('make restart')).toBeInTheDocument();
    expect(screen.getByText(/Fishhawk never runs it/)).toBeInTheDocument();
    fireEvent.click(button('I did this'));
    await screen.findByText('Marked as done: A3.');
    expect(sent().body).toEqual({ choice: 'done' });
  });

  it('is declined only with a reason', async () => {
    const { sent } = open(task());
    await title();
    expect(button('Decline')).toBeDisabled();
    type('Note for the asker', 'Not today');
    fireEvent.click(button('Decline'));
    await waitFor(() => expect(sent().body).toEqual({ choice: 'declined', reason: 'Not today' }));
  });
});
