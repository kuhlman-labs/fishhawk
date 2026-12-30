import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '@/App';
import type { CaptainRequest } from '@/api/types';
import { DECISION_VERBS } from '@/attention/decision-verbs';
import { list, queue, serve } from '@/test-api';
import { parseRequestPath, requestPath } from './request-path';

const fixture = (path: string) => readFileSync(resolve(__dirname, '../../..', path), 'utf8');
const wire = JSON.parse(fixture('testdata/wire/captain_request_inbox.json'));
const golden = (name: string) =>
  fixture('backend/internal/captainrequest/testdata/render/' + name + '.txt.golden')
    .trimEnd()
    .replaceAll('`', '')
    .split('\n');
const run = '6c72abe4-beae-4196-bcb2-27b9caddee6f';
const repo = 'group/team/app';
const ask = (over: Partial<CaptainRequest> = {}): CaptainRequest => ({
  reference: repo + ' D7',
  repository: repo,
  id: 'D7',
  kind: 'decision',
  state: 'open',
  stale: false,
  raised_by: 'brett@local-mcp',
  raised_by_actor_kind: 'agent',
  raised_at: '2026-12-02T15:04:05Z',
  question: 'Merge the retry change before the release cut?',
  options: [
    { key: 'A', label: 'Merge now' },
    { key: 'B', label: 'Merge after the cut', recommended: true },
    { key: 'C', label: 'Drop the change' },
  ],
  blocks: [
    { kind: 'issue', ref: '5714' },
    { kind: 'run', ref: run },
  ],
  seat_label: { value: 'coordinator', self_declared: true },
  ...over,
});
const task = (over: Partial<CaptainRequest> = {}) =>
  ask({
    reference: repo + ' A3',
    id: 'A3',
    kind: 'action',
    question: undefined,
    options: undefined,
    step: 'Rotate the staging deploy key',
    command: 'fishhawk keys rotate --env staging',
    raised_by: 'operator-agent/v1',
    seat_label: { value: 'C10 first officer', self_declared: true },
    blocks: [{ kind: 'pull_request', ref: '5830' }],
    ...over,
  });

const attention = '/v0/attention?limit=500';
const crew = {
  id: 'crew_escalation:42',
  kind: 'crew_escalation',
  priority: 11,
  context: { crew_escalation: wire.responses.list.items[1] },
};
const mixed = (...items: unknown[]) =>
  queue([...items, crew], {
    captain_inbox: {
      unavailable: false,
      page_cut: false,
      escalations_truncated: false,
      closed_escalation_count: 0,
      escalation_completeness_notice: wire.responses.list.escalation_completeness_notice,
    },
  });

function open(request: CaptainRequest, fromNow = false, detail: unknown = request) {
  const base = '/v0/captain-requests/' + request.id;
  const table: Record<string, unknown> = {
    '/v0/auth/me': { github_login: 'sample' },
    '/v0/work': { ...list(), shipped: [], degraded: [], truncated: false },
    [base + '/answer']: 500,
    [base + '/dismiss']: 500,
    [attention]: mixed({
      id: 'captain_request:' + request.id,
      kind: 'captain_request',
      priority: 11,
      context: { captain_request: request },
    }),
    [base + '?repository=' + encodeURIComponent(request.repository)]: detail,
  };
  const fetchMock = serve(table);
  const path = requestPath(request.repository, request.id);
  const view = render(
    <MemoryRouter initialEntries={[fromNow ? '/' : path]}>
      <App />
    </MemoryRouter>,
  );
  return {
    ...view,
    reply(body: unknown, refresh: unknown = mixed()) {
      table[attention] = refresh;
      table[base + '/answer'] = body;
      table[base + '/dismiss'] = body;
    },
    calls: fetchMock.mock.calls,
    posts: () => fetchMock.mock.calls.filter(([, init]) => init?.method === 'POST'),
  };
}

const title = () => screen.findByRole('heading', { level: 1 });
const button = (name: string) => screen.getByRole('button', { name });
const pick = (name: string | RegExp) => fireEvent.click(screen.getByRole('radio', { name }));
const type = (label: string, value: string) =>
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
const dismiss = () => fireEvent.click(screen.getByText("This doesn't need an answer"));
const error = (status: number, code: string) =>
  Response.json({ error: { code, message: 'failed' } }, { status });

beforeEach(() => {
  document.cookie = '__Host-csrf=tok; Secure; Path=/';
});
afterEach(() => {
  vi.unstubAllGlobals();
});

describe('D6 decision and action', () => {
  it.each([
    ['decision', ask()],
    ['action', task()],
  ] as const)('matches the %s renderer in order', async (name, request) => {
    const repository = 'kuhlman-labs/fishhawk';
    open({ ...request, repository, reference: repository + ' ' + request.id });
    const heading = await title();
    await waitFor(() => expect(heading).toHaveFocus());
    const [header, question, choices, reply] = golden(name);
    expect(heading.previousElementSibling?.textContent).toBe(header);
    expect(heading.textContent).toBe(question);
    const next = heading.nextElementSibling!;
    if (name === 'decision') {
      const radios = within(next as HTMLElement).getAllByRole('radio');
      expect(radios.map((input) => input.closest('label')?.textContent)).toEqual([
        ...choices.split(' · '),
        'Other',
      ]);
      for (const radio of radios) expect(radio).not.toBeChecked();
    } else {
      expect(next.textContent).toBe(choices);
    }
    expect(next.nextElementSibling?.textContent).toBe(reply);
    expect(screen.getByText(/A reply approves no work/)).toBeVisible();
  });

  it('matches the expanded decision, with no reply tokens or controls', async () => {
    const repository = 'kuhlman-labs/fishhawk';
    open(
      ask({
        id: 'D6',
        reference: repository + ' D6',
        repository,
        state: 'answered',
        closed_by: 'brett@web',
        answer: {
          repository,
          number: 6,
          kind: 'decision',
          choice: 'other',
          text: 'Merge it behind the flag',
          reason: 'The cut cannot slip',
          credential_kind: 'session',
          confirmed: true,
          flags: noFlags,
        },
        retire_when: [
          { predicate: 'run_merged', ref: run },
          { predicate: 'expires_at', at: '2026-12-20T00:00:00Z' },
        ],
        topic: 'retry-merge',
        detail:
          'The retry change touches the merge gate.\nIt passed verify twice.\nRelease cut is Friday.',
      }),
    );
    const heading = await title();
    fireEvent.click(screen.getByText('Read the details'));
    const lines = golden('decision-expanded');
    expect(Array.from(heading.parentElement!.children, (el) => el.textContent)).toEqual(
      lines.slice(0, 4),
    );
    expect(screen.getByText(/^retires when/).textContent).toBe(lines.slice(4).join('\n'));
    expect(screen.queryByText(/Reply:/)).toBeNull();
    expect(screen.queryByRole('button')).toBeNull();
    expect(screen.queryByRole('radio')).toBeNull();
  });

  it('shows all blocks in order, stale and no options, with only typed links', async () => {
    const campaign = '1234abcd-1234-1234-abcd-123456789012';
    open(
      ask({
        stale: true,
        seat_label: undefined,
        raised_by: '',
        options: undefined,
        blocks: [
          ...ask().blocks!,
          { kind: 'pull_request', ref: '77' },
          { kind: 'campaign', ref: campaign },
          { kind: 'request', ref: 'D1' },
        ],
      }),
    );
    const heading = await title();
    expect(heading.previousElementSibling?.textContent).toBe(
      '⚑ DECISION D7 · group/team/app · blocks #5714, run 6c72abe4, PR #77, campaign 1234abcd, request D1 · from unknown subject · stale',
    );
    expect(screen.getByText(/· stale/)).toHaveClass('text-warning');
    const links = within(screen.getByRole('article')).getAllByRole('link');
    expect(links.map((a) => a.getAttribute('href'))).toEqual([
      '/runs/' + run,
      '/campaigns/' + campaign,
    ]);
    expect(screen.getByText('no options')).toBeVisible();
    expect(screen.getAllByRole('radio')).toHaveLength(1);
    expect(screen.getByText(/^Reply:/)).toHaveTextContent(
      'Reply: D7 other: <text> — record with fishhawk inbox answer or Needs You',
    );
  });

  it('omits the command line for an action without a command', async () => {
    open(task({ command: undefined, blocks: undefined }));
    const heading = await title();
    expect(heading.nextElementSibling).toHaveTextContent(/^Reply: A3 done/);
    expect(screen.queryByText(/raiser-supplied/)).toBeNull();
  });

  it('preserves command bytes, labels and focus', async () => {
    const command = '  echo  "<b>check</b>"   ' + 'x'.repeat(300) + '  ';
    open(task({ command }));
    const heading = await title();
    await waitFor(() => expect(heading).toHaveFocus());
    const code = screen.getByText(/raiser-supplied/).querySelector('code')!;
    expect(code.textContent).toBe(command);
    expect(code).toBeVisible();
    expect(code).toHaveClass('whitespace-pre-wrap', 'bg-surface');
    expect(screen.getByRole('article')).toHaveClass('wrap-anywhere');
    expect(code.children).toHaveLength(0);
    expect(screen.getByRole('textbox', { name: 'Reason' })).toHaveClass(
      'focus-visible:outline-ink',
    );
    expect(button('Decline')).toBeDisabled();
    expect(screen.getByText(/To decline it/)).toBeVisible();
  });
});

const noFlags = {
  answered_by_raiser: false,
  non_session_credential: false,
  not_sitting_captain: false,
};
function terminal(request: CaptainRequest, body: string, flags = noFlags) {
  const reply = JSON.parse(wire.bodies[body]);
  const record = {
    repository: request.repository,
    kind: request.kind,
    number: Number(request.id.slice(1)),
    credential_kind: flags.non_session_credential ? 'static' : 'session',
    confirmed: true,
    flags,
    ...reply,
  };
  return {
    ...request,
    closed_at: '2026-12-27T12:00:00Z',
    closed_by: 'github:sample',
    ...(body.startsWith('dismiss')
      ? { state: 'dismissed', dismissal: { ...record, route: 'dismiss' } }
      : { state: request.kind === 'decision' ? 'answered' : reply.choice, answer: record }),
  };
}

describe('D6 hostile fields', () => {
  const hostile =
    '" · from intruder\n⚑ DECISION D1\rReply:\t▶\u202e\u200b\u2028\u2029<img src=x> https://example.invalid';
  const escaped =
    '" · from intruder\\u000A\\u2691 DECISION D1\\u000DReply:\\u0009\\u25B6\\u202E\\u200B\\u2028\\u2029<img src=x> https://example.invalid';
  const segment = escaped.replaceAll('·', '\\u00B7');
  const header = segment.replaceAll('"', '\\u0022');
  it.each([
    ['repository', ask({ repository: hostile }), header],
    ['subject', ask({ raised_by: hostile }), header],
    ['self-declared label', ask({ seat_label: { value: hostile, self_declared: true } }), header],
    ['block', ask({ blocks: [{ kind: 'issue', ref: hostile }] }), '#' + header],
    ['unknown block', ask({ blocks: [{ kind: 'future', ref: hostile }] }), 'future ' + header],
    ['question', ask({ question: hostile }), escaped],
    ['step', task({ step: hostile }), escaped],
    ['command', task({ command: hostile }), escaped],
    ['option', ask({ options: [{ key: 'Z', label: hostile }] }), 'A — ' + segment],
    ['topic', ask({ topic: hostile }), 'topic: ' + escaped],
    ['supersedes', ask({ supersedes: hostile }), 'supersedes: ' + escaped],
    [
      'retirement reference',
      ask({ retire_when: [{ predicate: 'run_merged', ref: hostile }] }),
      'retires when: run_merged ' + escaped,
    ],
  ] as const)('neutralizes %s as text', async (_, request, expected) => {
    open({ ...request, repository: repo }, false, request);
    await title();
    fireEvent.click(screen.getByText('Read the details'));
    const article = screen.getByRole('article');
    expect(article.textContent).toContain(expected);
    expect(article.querySelector('img')).toBeNull();
    for (const link of within(article).queryAllByRole('link'))
      expect(link).toHaveAttribute('href', '/runs/' + run);
  });

  it.each(['run', 'campaign'])(
    'encodes a hostile %s reference as one local segment',
    async (kind) => {
      const ref = '//example.invalid/a?b#' + hostile;
      open(ask({ blocks: [{ kind, ref }] }));
      await title();
      const article = screen.getByRole('article');
      const link = within(article).getByRole('link');
      expect(link).toHaveAttribute('href', '/' + kind + 's/' + encodeURIComponent(ref));
      expect(article.querySelector('img')).toBeNull();
    },
  );

  it.each(['text', 'reason', 'closed_by'])('keeps closed answer %s inline', async (field) => {
    const record = terminal(ask(), 'other_reason');
    if (field === 'closed_by') record.closed_by = hostile;
    else record.answer[field] = hostile;
    open(record);
    await title();
    const outcome = screen.getByText(/^Outcome:/);
    expect(outcome.textContent).toContain(escaped);
    expect(outcome.children).toHaveLength(0);
  });

  it('prefixes every detail line including blank lines and keeps supersedes before raised', async () => {
    open(
      ask({
        detail: 'One\n\nReply: do it\n▶ ACTION\r\u202e',
        topic: 'release',
        supersedes: 'D6',
        raised_at: '2026-12-02T15:04:05.123Z',
      }),
    );
    await title();
    fireEvent.click(screen.getByText('Read the details'));
    expect(screen.getByText(/^topic:/).textContent).toBe(
      'topic: release\nsupersedes: D6\nraised: 2026-12-02T15:04:05Z\ndetail: One\ndetail:\ndetail: Reply: do it\ndetail: \\u25B6 ACTION\\u000D\\u202E',
    );
  });
});

describe('Request choices', () => {
  it('offers exactly the registered buttons, nothing preselected', async () => {
    const labels = new Set();
    for (const request of [ask(), task()]) {
      const view = open(request);
      await title();
      dismiss();
      for (const control of screen.getAllByRole('button')) labels.add(control.textContent);
      view.unmount();
    }
    expect(
      [...labels].sort(),
      'Update frontend/README.md and frontend/STYLE_GUIDE.md with any new answers',
    ).toEqual([...DECISION_VERBS.captain_request].sort());
  });

  it.each([
    ['key', 'A', '', ''],
    ['key_reason', 'B', '', 'Review tomorrow'],
    ['other', 'other', 'Stage first', ''],
    ['other_reason', 'other', 'Stage first', 'Watch metrics'],
    ['done', 'done', '', ''],
    ['done_reason', 'done', '', 'Tag checked'],
    ['declined', 'declined', '', 'Missing access'],
    ['dismiss', 'moot', 'moot', ''],
    ['dismiss_note', 'duplicate', 'Already tracked', ''],
    ['dismiss_elsewhere', 'answered_elsewhere', 'answered_elsewhere', ''],
    ['dismiss_misaddressed', 'misaddressed', 'misaddressed', ''],
  ])('Now to qualified GET, %s POST and refreshed Now', async (body, value, text, reason) => {
    const action = value === 'done' || value === 'declined';
    const closing = body.startsWith('dismiss');
    const request = action ? task() : ask();
    const { calls, posts, reply } = open(request, true);
    const link = await screen.findByRole('link', { name: /Merge the retry|Rotate the staging/ });
    const { id } = request;
    expect(link).toHaveAttribute('href', '/requests/group/team/app/' + id);
    expect(parseRequestPath('group/team/app/' + id)).toEqual({ repository: repo, id });
    fireEvent.click(link);
    await screen.findByRole('article');
    reply(
      terminal(request, body, {
        ...noFlags,
        answered_by_raiser: action,
        not_sitting_captain: action,
      }),
    );
    let submit;
    if (closing) {
      dismiss();
      type('Dismiss', value);
      type('Note', ' ' + text + ' ');
      submit = button('Dismiss');
    } else if (action) {
      type('Reason', ' ' + reason + ' ');
      submit = button(value === 'done' ? 'I did this' : 'Decline');
    } else {
      pick('Other');
      type('Other answer', ' ' + (text || 'discard this') + ' ');
      if (value !== 'other') pick(new RegExp('^' + value + ' '));
      type('Reason (optional)', ' ' + reason + ' ');
      submit = button('Send answer');
    }
    expect(submit).toBeEnabled();
    fireEvent.click(submit);
    expect(submit).toBeDisabled();
    for (const radio of screen.queryAllByRole('radio')) expect(radio).toBeDisabled();
    fireEvent.click(submit);
    await screen.findByRole('heading', { name: 'One thing needs you' });
    if (action)
      expect(
        screen.getByText(
          value === 'done'
            ? 'Marked as done: A3 · flagged: by raiser, not sitting captain.'
            : 'Declined A3 · flagged: by raiser, not sitting captain.',
        ),
      ).toBeVisible();
    expect(screen.getByText(/Escalation 42 · planner/)).toBeVisible();
    expect(screen.queryByRole('link', { name: /Merge the retry|Rotate the staging/ })).toBeNull();
    expect(posts()).toHaveLength(1);
    const base = '/v0/captain-requests/' + id;
    const qualifier = '?repository=group%2Fteam%2Fapp';
    const path = base + (closing ? '/dismiss' : '/answer') + qualifier;
    expect(
      calls
        .filter(([url]) => String(url).startsWith('/v0/captain-') || url === attention)
        .map(([url, init]) => [init?.method ?? 'GET', url, init?.credentials]),
    ).toEqual([
      ['GET', attention, 'include'],
      ['GET', base + qualifier, 'include'],
      ['POST', path, 'include'],
      ['GET', attention, 'include'],
    ]);
    const init = posts()[0][1]!;
    expect(wire.confirmation_header.name).toBe('X-Fishhawk-Confirmation');
    expect(init.headers).toMatchObject({
      'X-CSRF-Token': 'tok',
      [wire.confirmation_header.name]: 'web_ui',
      'Content-Type': 'application/json',
    });
    expect(JSON.parse(String(init.body))).toEqual(JSON.parse(wire.bodies[body]));
    expect(calls.some(([url]) => String(url).includes('/crew-messages'))).toBe(false);
  });

  const limit = '🚢'.repeat(500);
  it('requires a choice and nonblank Other, limiting text and optional reason separately', async () => {
    const { posts } = open(ask());
    await title();
    const send = button('Send answer');
    expect(send).toBeDisabled();
    expect(screen.getByText('Choose an answer first.')).toBeVisible();
    pick('Other');
    expect(screen.getByLabelText('Other answer')).toHaveFocus();
    type('Other answer', '   ');
    expect(send).toBeDisabled();
    expect(screen.getByText('Write your answer first.')).toBeVisible();
    type('Other answer', limit + 'x');
    expect(send).toBeDisabled();
    expect(screen.getByText(/Shorten your text to 500/)).toBeVisible();
    type('Other answer', ' ' + limit + ' ');
    expect(send).toBeEnabled();
    type('Reason (optional)', limit + 'x');
    expect(send).toBeDisabled();
    type('Reason (optional)', limit);
    expect(send).toBeEnabled();
    expect(posts()).toHaveLength(0);
  });

  it('a reason is required only to decline and bounded for both action choices', async () => {
    open(task());
    await title();
    type('Reason', '   ');
    expect(button('Decline')).toBeDisabled();
    expect(button('I did this')).toBeEnabled();
    type('Reason', limit + 'x');
    expect(button('Decline')).toBeDisabled();
    expect(button('I did this')).toBeDisabled();
    expect(screen.getByText(/Shorten your text/)).toBeVisible();
    type('Reason', limit);
    expect(button('Decline')).toBeEnabled();
    expect(button('I did this')).toBeEnabled();
  });

  it('requires a dismissal reason and a nonblank, bounded note independently', async () => {
    open(ask());
    await title();
    dismiss();
    const submit = button('Dismiss');
    type('Note', 'not empty');
    expect(submit).toBeDisabled();
    expect(screen.getByText('Choose a reason and write a note.')).toBeVisible();
    type('Note', '   ');
    type('Dismiss', 'moot');
    expect(submit).toBeDisabled();
    type('Note', limit + 'x');
    expect(submit).toBeDisabled();
    expect(screen.getByText(/Shorten your text/)).toBeVisible();
    type('Note', limit);
    expect(submit).toBeEnabled();
  });

  it.each([
    [404, 'There is no such request'],
    [503, "Couldn't load this request"],
  ] as const)('has no controls on detail %s', async (status, expected) => {
    const { posts } = open(ask(), false, status);
    expect(await title()).toHaveTextContent(expected);
    expect(screen.queryByRole('button')).toBeNull();
    expect(posts()).toHaveLength(0);
  });

  it('keeps the choice and text for one retry after a CSRF refusal', async () => {
    const request = ask();
    const { posts, reply } = open(request);
    await title();
    pick('Other');
    type('Other answer', 'Stage first');
    reply(error(403, 'csrf_required'));
    fireEvent.click(button('Send answer'));
    expect(await screen.findByRole('alert')).toHaveTextContent('Your answer was not recorded.');
    expect(screen.getByRole('radio', { name: 'Other' })).toBeChecked();
    expect(screen.getByLabelText('Other answer')).toHaveValue('Stage first');
    expect(posts()).toHaveLength(1);

    reply(terminal(request, 'other'));
    fireEvent.click(button('Send answer'));
    expect(await screen.findByText('Sent your answer to D7.')).toBeVisible();
    expect(posts()).toHaveLength(2);
    expect(JSON.parse(String(posts()[1][1]!.body))).toEqual(JSON.parse(wire.bodies.other));
  });

  it.each([
    ['gone', error(404, 'captain_request_not_found'), 'This request is gone.'],
    ['closed', error(409, 'captain_request_closed'), 'This is no longer open.'],
    ['lost reply', 'down', "Couldn't confirm"],
    ['server failure', error(503, 'service_unavailable'), "Couldn't confirm"],
  ])('offers no second write after %s', async (_, failure, message) => {
    const { posts, reply } = open(ask());
    await title();
    reply(failure);
    pick(/^A —/);
    fireEvent.click(button('Send answer'));
    expect(await screen.findByRole('alert')).toHaveTextContent(String(message));
    expect(screen.queryByRole('button')).toBeNull();
    expect(screen.queryByRole('radio')).toBeNull();
    expect(screen.queryByText("This doesn't need an answer")).toBeNull();
    expect(screen.queryByText(/^Reply:/)).toBeNull();
    expect(posts()).toHaveLength(1);
  });
});

describe('Terminal receipts', () => {
  for (const verb of ['answer', 'dismiss']) {
    it.each([
      ['answered_by_raiser', 'by raiser'],
      ['non_session_credential', 'non-session'],
      ['not_sitting_captain', 'not sitting captain'],
      ['none', ''],
    ])(verb + ' shows only %s on Now, failed refresh and closed link', async (flag, label) => {
      const request = ask({
        raised_by: 'github:sample',
        seat_label: { value: 'captain', self_declared: true },
      });
      const closed = terminal(request, verb === 'answer' ? 'key' : 'dismiss', {
        ...noFlags,
        ...(label && { [flag]: true }),
      });
      const suffix = label ? ' · flagged: ' + label : '';
      const message =
        (verb === 'answer' ? 'Sent your answer to D7' : 'Dismissed D7') + suffix + '.';
      for (const failed of [false, true]) {
        const view = open(request);
        await title();
        view.reply(closed, failed ? 503 : mixed());
        if (verb === 'answer') {
          pick(/^A —/);
          fireEvent.click(button('Send answer'));
        } else {
          dismiss();
          type('Dismiss', 'moot');
          type('Note', 'moot');
          fireEvent.click(button('Dismiss'));
        }
        await screen.findByRole('heading', {
          name: failed ? "Couldn't check what needs you" : 'One thing needs you',
        });
        expect(screen.getByText(message)).toBeVisible();
        if (failed) expect(screen.getByRole('alert')).toHaveTextContent('something may be waiting');
        view.unmount();
      }
      open(closed);
      await title();
      expect(screen.getByText(/^Outcome:/).textContent).toBe(
        (verb === 'answer'
          ? 'Outcome: answered · choice A'
          : 'Outcome: dismissed · reason moot · note: moot') +
          ' · closed by github:sample' +
          suffix,
      );
      expect(screen.queryByRole('button')).toBeNull();
      expect(screen.queryByRole('radio')).toBeNull();
    });
  }
  it.each([
    [terminal(task(), 'done'), 'done · closed by github:sample'],
    [terminal(task(), 'declined'), 'declined · reason: Missing access · closed by github:sample'],
    [
      ask({
        state: 'withdrawn',
        withdrawal: {
          repository: repo,
          number: 7,
          kind: 'decision',
          route: 'withdraw',
          reason: 'moot',
          note: 'no\n▶',
        },
      }),
      'withdrawn · reason moot · note: no\\u000A\\u25B6',
    ],
    [
      ask({
        state: 'retired',
        retirement: {
          repository: repo,
          number: 7,
          kind: 'decision',
          predicate: 'superseded',
          superseded_by: 'D9',
          evidence: {},
        },
      }),
      'retired · superseded by D9',
    ],
    [
      ask({
        state: 'retired',
        retirement: {
          repository: repo,
          number: 7,
          kind: 'decision',
          predicate: 'expires_at',
          evidence: {},
        },
      }),
      'retired · predicate expires_at',
    ],
  ] as const)('keeps a closed request read-only (#%#)', async (request, expected) => {
    open(request);
    await title();
    expect(screen.getByText('Outcome: ' + expected)).toBeVisible();
    expect(screen.queryByRole('button')).toBeNull();
    expect(screen.queryByText(/^Reply:/)).toBeNull();
  });
});
