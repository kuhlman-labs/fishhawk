import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { Link, MemoryRouter } from 'react-router';
import { App } from '@/App';
import { CSRF_COOKIE_NAME, CSRF_HEADER_NAME } from '@/api/client';
import type { AttentionItem, AttentionList } from '@/api/types';
import { DECISION_VERBS, isDrivePlaneVerb } from '@/attention/decision-verbs';
import { gateFixtures } from '@/test-api';
import { waitedFor } from '@/lib/words';
import { WorkLink } from './parts';

/*
 * Drives the real app from URL to request, on the backend's own wire fixture.
 */
const golden = JSON.parse(
  readFileSync(resolve(__dirname, '../../../testdata/wire/attention_list.json'), 'utf8'),
) as AttentionList;
const request = golden.items.find((i) => i.kind === 'scope_amendment')!;
const decisionUrl = `/v0/runs/${request.run_id}/scope-amendments/${request.amendment_id}/decision`;

const NO_WORK = {
  items: [],
  shipped: [],
  total: 0,
  truncated: false,
  degraded: [],
  checked_at: '2026-09-02T00:00:00Z',
};

type Reply = { status: number; body: unknown } | 'network-error';

function open(
  list: Partial<AttentionList> | Reply,
  {
    itemId = request.id,
    reply = { status: 200, body: {} } as Reply,
    stage = { status: 200, body: { state: 'awaiting_approval' } } as Reply | Promise<Reply>,
    gate = { status: 503, body: {} } as Reply | Response | Promise<Reply>,
    next = undefined as AttentionItem | undefined,
  } = {},
) {
  const send = (r: Reply) => {
    if (r === 'network-error') throw new TypeError('Failed to fetch');
    return new Response(JSON.stringify(r.body), {
      status: r.status,
      headers: { 'Content-Type': 'application/json' },
    });
  };
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (url === '/v0/auth/me') return send({ status: 200, body: { github_login: 'sample' } });
    if (init?.method === 'POST') return send(reply);
    if (url.startsWith('/v0/stages/')) return send(await stage);
    if (url.endsWith('/gate-view')) {
      if (next && url === `/v0/runs/${next.run_id}/gate-view`)
        return send({ status: 200, body: { ...wire, run_id: next.run_id } });
      return gate instanceof Response ? gate : send(await gate);
    }
    if (url === '/v0/work') return send({ status: 200, body: NO_WORK });
    if (list === 'network-error' || 'status' in list) return send(list as Reply);
    return send({
      status: 200,
      body: { items: [], truncated: false, degraded: [], scanned_runs: 1, ...list },
    });
  });
  vi.stubGlobal('fetch', fetchMock);
  render(
    <MemoryRouter initialEntries={[`/decisions/${itemId}`]}>
      {next && <Link to={`/decisions/${next.id}`}>Next item</Link>}
      <App />
    </MemoryRouter>,
  );
  return {
    fetchMock,
    posts: () => fetchMock.mock.calls.filter(([, init]) => init?.method === 'POST'),
  };
}

const withPaths = (n: number): AttentionItem => ({
  ...structuredClone(request),
  context: {
    reason: 'needed',
    requested_paths: Array.from({ length: n }, (_, i) => ({
      path: `src/file-${i}.ts`,
      operation: 'create',
    })),
  },
});
const verbs = () => [...document.querySelectorAll('[data-decision-verb]')];
const allow = () => screen.findByRole('button', { name: 'Allow this file' });

beforeEach(() => vi.unstubAllGlobals());
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('pathless inbox items', () => {
  const mixed = JSON.parse(
    readFileSync(resolve(__dirname, '../../../testdata/wire/attention_list_mixed.json'), 'utf8'),
  ) as AttentionList;

  it.each(['captain_request:D1', 'crew_escalation:2'])(
    'does not offer a decision at %s',
    async (itemId) => {
      const { posts } = open(mixed, { itemId });
      expect(await screen.findByRole('heading', { level: 1 })).toHaveTextContent(
        "This can't be answered here",
      );
      expect(verbs()).toHaveLength(0);
      expect(screen.queryByRole('button')).toBeNull();
      expect(posts()).toHaveLength(0);
    },
  );

  it('omits WorkLink without a path', () => {
    const { container } = render(
      <MemoryRouter>
        <WorkLink item={mixed.items.at(-1)!} />
      </MemoryRouter>,
    );
    expect(container).toBeEmptyDOMElement();
  });
});

describe('file request decision', () => {
  it('asks one question and shows what decides it', async () => {
    open(golden);
    const title = await screen.findByRole('heading', { level: 1 });
    expect(title).toHaveTextContent('Let the agent change one more file?');
    await waitFor(() => expect(title).toHaveFocus());
    expect(screen.getByText('backend/internal/audit/categories.go')).toBeInTheDocument();
    expect(screen.getByText(request.context.reason!)).toBeInTheDocument();
    expect(screen.getByText('Biggest risk').nextSibling).toHaveTextContent(/^Unknown/);
    expect(screen.getByText('Not checked')).toBeInTheDocument();
    expect(screen.getByText("You can't undo this here.")).toBeInTheDocument();
  });

  it('counts several files', async () => {
    open({ items: [withPaths(3)] });
    expect(await screen.findByRole('heading', { level: 1 })).toHaveTextContent(
      'Let the agent change three more files?',
    );
    expect(screen.getByRole('button', { name: 'Allow these files' })).toBeInTheDocument();
  });

  it('offers exactly the declared answers and nothing that restarts work', async () => {
    open(golden);
    await allow();
    expect(verbs().map((el) => el.getAttribute('data-decision-verb'))).toEqual([
      ...DECISION_VERBS.scope_amendment,
    ]);
    for (const el of verbs()) {
      expect(el.textContent).toContain(el.getAttribute('data-decision-verb'));
    }
    for (const el of [...screen.getAllByRole('button'), ...screen.getAllByRole('link')]) {
      expect(isDrivePlaneVerb(el.textContent ?? ''), `"${el.textContent}"`).toBe(false);
    }
  });

  it('records an allow once, with the CSRF token, then confirms it on the list', async () => {
    document.cookie = `${CSRF_COOKIE_NAME}=tok; Secure; Path=/`;
    const { posts } = open(golden);
    const button = await allow();
    fireEvent.click(button);
    fireEvent.click(button);

    expect(await screen.findByRole('heading', { level: 1, name: /need/ })).toBeInTheDocument();
    expect(screen.getByText(/^Allowed one more file for "Amendment run"\.$/)).toBeVisible();
    expect(posts()).toHaveLength(1);
    const [url, init] = posts()[0];
    expect(url).toBe(decisionUrl);
    expect(JSON.parse(String(init!.body))).toEqual({ decision: 'approve' });
    expect(new Headers(init!.headers).get(CSRF_HEADER_NAME)).toBe('tok');
  });

  it('sends a denial with the message the person typed', async () => {
    const { posts } = open(golden);
    fireEvent.change(await screen.findByLabelText(/message to the agent/i), {
      target: { value: '  Reuse the existing event.  ' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'Deny' }));
    await screen.findByRole('heading', { level: 1, name: /need/ });
    expect(screen.getByText(/^Denied one more file/)).toBeVisible();
    expect(JSON.parse(String(posts()[0][1]!.body))).toEqual({
      decision: 'deny',
      reason: 'Reuse the existing event.',
    });
  });

  it.each([
    ['amendment_already_decided', /someone already answered/i],
    ['amendment_lapsed', /ended without an answer/i],
  ])('stops offering answers after %s', async (error, message) => {
    open(golden, { reply: { status: 409, body: { error } } });
    fireEvent.click(await allow());
    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent(message);
    expect(alert).toHaveTextContent('Your answer was not recorded.');
    expect(verbs()).toHaveLength(0);
  });

  it('keeps the message and lets the person try again after a refusal', async () => {
    open(golden, {
      reply: { status: 403, body: { error: 'insufficient_scope', message: 'No access.' } },
    });
    fireEvent.change(await screen.findByLabelText(/message to the agent/i), {
      target: { value: 'note' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'Allow this file' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('No access.');
    expect(screen.getByRole('button', { name: 'Allow this file' })).toBeEnabled();
    expect(screen.getByLabelText(/message to the agent/i)).toHaveValue('note');
  });

  it("doesn't claim an outcome when the connection fails", async () => {
    open(golden, { reply: 'network-error' });
    fireEvent.click(await allow());
    expect(await screen.findByRole('alert')).toHaveTextContent(/couldn't confirm/i);
    expect(verbs()).toHaveLength(0);
  });

  it.each([
    ['run', { run_id: undefined }],
    ['request', { amendment_id: undefined }],
    ['files', { context: { reason: 'x', requested_paths: [] } }],
  ])('refuses to answer when the %s is missing', async (_, missing) => {
    const { posts } = open({ items: [{ ...structuredClone(request), ...missing }] });
    expect(await screen.findByText("This can't be answered here")).toBeInTheDocument();
    expect(verbs()).toHaveLength(0);
    expect(posts()).toHaveLength(0);
  });

  it('shows agent text as text, never as markup', async () => {
    const item = withPaths(1);
    item.context.reason = '<img src=x onerror=alert(1)> **now**';
    open({ items: [item] });
    expect(await screen.findByText(item.context.reason)).toBeInTheDocument();
    expect(document.querySelector('img')).toBeNull();
  });
});

describe('finding a decision', () => {
  it('asks for the longest list the server allows', async () => {
    const { fetchMock } = open(golden);
    await allow();
    expect(fetchMock.mock.calls.map(([url]) => url)).toContain('/v0/attention?limit=500');
  });

  it('says so when a complete list no longer has it', async () => {
    open({ items: [] });
    expect(await screen.findByText("This isn't waiting for a decision")).toBeInTheDocument();
  });

  it.each([
    ['truncated', { truncated: true }],
    ['degraded', { degraded: [{ reason: 'stage_read_failed' as const }] }],
  ])("doesn't call it answered when the list is %s", async (_, partial) => {
    open({ items: [], ...partial });
    expect(await screen.findByText("Couldn't confirm this decision")).toBeInTheDocument();
    expect(screen.queryByText(/isn't waiting/)).not.toBeInTheDocument();
  });

  it('warns beside a decision found in an incomplete list', async () => {
    open({ items: [request], truncated: true });
    expect(await screen.findByRole('alert')).toHaveTextContent(/others may be missing/);
    expect(await allow()).toBeEnabled();
  });

  it('reports a failed read without implying a decision', async () => {
    open({ status: 500, body: { error: 'internal_error' } });
    await waitFor(() =>
      expect(screen.getByText("Couldn't load this decision")).toBeInTheDocument(),
    );
    expect(verbs()).toHaveLength(0);
  });

  it('offers no answer for a kind this client does not know', async () => {
    const item = { ...request, kind: 'future_kind' as unknown as AttentionItem['kind'] };
    open({ items: [item] });
    expect(await screen.findByText("This can't be answered here")).toBeInTheDocument();
    expect(verbs()).toHaveLength(0);
  });
});

describe('waitedFor', () => {
  const now = Date.parse('2026-12-26T12:00:00Z');
  it.each([
    ['2026-12-26T11:59:30Z', 'less than a minute'],
    ['2026-12-26T11:40:00Z', '20 min'],
    ['2026-12-26T10:00:00Z', '2 h'],
    ['2026-12-25T11:00:00Z', '1 day'],
    ['2026-12-22T12:00:00Z', '4 days'],
    ['not a date', null],
  ])('%s', (iso, expected) => expect(waitedFor(iso, now)).toBe(expected));
});

const wire = JSON.parse(
  readFileSync(resolve(__dirname, '../../../testdata/wire/gate_view.json'), 'utf8'),
);
const change = structuredClone(golden.items.find((i) => i.kind === 'review_gate')!);
change.context.answered_on = 'fishhawk';
change.context.stage_kind = 'implement';
const concern = golden.items.find((i) => i.kind === 'paged_concern')!;
const split = golden.items.find((i) => i.kind === 'split_verdict')!;
const suggestion = golden.items.find((i) => i.context.waive_proposal)!;
const loading =
  'Loading what reviewers read. The answers appear after that, or after 20 seconds at the latest.';
const approve = { name: 'Approve change' };
const gateFor = (item: AttentionItem, over = {}) => ({
  status: 200,
  body: { ...wire, run_id: item.run_id, ...over },
});
const show = (
  item: AttentionItem,
  gate: Reply | Response | Promise<Reply>,
  stage?: Reply | Promise<Reply>,
) => open({ items: [item] }, { itemId: item.id, gate, stage });
const paths = (mock: ReturnType<typeof open>['fetchMock']) =>
  mock.mock.calls.map(([url]) => String(url)).filter((url) => url.includes('gate-view'));

describe('review evidence on a decision', () => {
  it('waits for review evidence while the local stage is ready', async () => {
    const held = Promise.withResolvers<Reply>();
    const stage = Promise.withResolvers<Reply>();
    const { fetchMock, posts } = show(change, held.promise, stage.promise);
    const url = `/v0/stages/${change.stage_id}`;
    await waitFor(() => expect(fetchMock.mock.calls.map(([path]) => path)).toContain(url));
    await act(async () =>
      stage.resolve({ status: 200, body: { id: change.stage_id, state: 'awaiting_approval' } }),
    );
    expect(screen.queryByRole('button', approve)).toBeNull();
    const heading = screen.getByRole('heading', { name: 'Approve this change?' });
    expect(heading).toBeVisible();
    expect(screen.getByText('The change is for ‘Review gate run’.')).toBeVisible();
    const link = screen.getByRole('link', { name: 'Open it on GitHub' });
    link.focus();
    expect(screen.getByText(loading)).toBeVisible();
    expect(screen.queryByRole('textbox')).toBeNull();
    expect(paths(fetchMock)).toEqual([`/v0/runs/${change.run_id}/gate-view`]);
    expect(posts()).toHaveLength(0);
    await act(async () => held.resolve(gateFor(change)));
    expect(screen.getByRole('button', approve)).toBeEnabled();
    expect(screen.queryByText(loading)).toBeNull();
    expect(screen.getByRole('heading', { level: 1 })).toBe(heading);
    expect(link).toHaveFocus();
    expect(screen.getByText(/The pushed version differed/)).toBeVisible();
    expect(posts()).toHaveLength(0);
  });

  it('shows the review while the local stage is still loading', async () => {
    const stage = Promise.withResolvers<Reply>();
    const { posts } = show(change, gateFor(change), stage.promise);
    expect(await screen.findByText('Reviewers')).toBeVisible();
    expect(screen.getByText('Loading the change…')).toBeVisible();
    expect(screen.queryByRole('button', approve)).toBeNull();
    await act(async () => stage.resolve({ status: 200, body: { state: 'awaiting_approval' } }));
    expect(screen.getByRole('button', approve)).toBeEnabled();
    expect(posts()).toEqual([]);
  });

  it('waits exactly 20 seconds and ignores the late reply', async () => {
    vi.useFakeTimers();
    const held = Promise.withResolvers<Reply>();
    const { posts } = show(change, held.promise);
    await act(() => vi.advanceTimersByTimeAsync(0));
    await act(() => vi.advanceTimersByTimeAsync(19999));
    expect(screen.getByText(loading)).toBeVisible();
    expect(verbs()).toEqual([]);
    await act(() => vi.advanceTimersByTimeAsync(1));
    expect(screen.getByRole('button', approve)).toBeEnabled();
    expect(screen.getByText(/couldn't read review evidence/)).toHaveTextContent(
      'Reload the page to try again.',
    );
    await act(async () => held.resolve(gateFor(change)));
    expect(screen.queryByText(/The pushed version differed/)).toBeNull();
    expect(posts()).toEqual([]);
  });

  it.each([concern, split, suggestion, golden.items.find((i) => i.kind === 'review_gate')!])(
    'keeps loaded details readable without answers or handoff while waiting on $id',
    async (item) => {
      const held = Promise.withResolvers<Reply>();
      const { posts } = show(item, held.promise);
      expect(await screen.findByText(loading)).toBeVisible();
      if (item.context.note) expect(screen.getByText(item.context.note)).toBeVisible();
      if (item.context.confirmation_note)
        expect(screen.getByText(item.context.confirmation_note)).toBeVisible();
      if (item.context.waive_proposal)
        expect(screen.getByText(/The matched string is the documented placeholder/)).toBeVisible();
      expect(document.querySelector('button,textarea,select')).toBeNull();
      expect(screen.queryByRole('link', { name: 'Open the pull request' })).toBeNull();
      await act(async () => held.resolve('network-error'));
      expect(screen.getByText(/couldn't read review evidence/)).toBeVisible();
      if (item.kind === 'review_gate')
        expect(screen.getByRole('link', { name: 'Open the pull request' })).toBeVisible();
      else
        expect(
          screen.getByRole('button', {
            name: item.context.waive_proposal ? 'Accept suggestion' : 'Waive concern',
          }),
        ).toBeDisabled();
      expect(posts()).toEqual([]);
    },
  );

  it('ignores a late previous-item response', async () => {
    const held = Promise.withResolvers<Reply>();
    const { fetchMock } = open(
      { items: [change, concern] },
      { itemId: change.id, gate: held.promise, next: concern },
    );
    await screen.findByText(loading);
    fireEvent.click(screen.getByText('Next item'));
    await screen.findByRole('button', { name: 'Waive concern' });
    await act(async () => held.resolve(gateFor(change, gateFixtures.problems)));
    expect(paths(fetchMock)).toEqual(
      [change, concern].map((i) => `/v0/runs/${i.run_id}/gate-view`),
    );
    expect(screen.queryByText(/fallback isolation/)).toBeNull();
    expect(screen.getByText(concern.context.note!)).toBeVisible();
    expect(screen.queryByRole('button', approve)).toBeNull();
  });

  it.each([
    ['503', { status: 503, body: { error: 'gate_view_unconfigured' } }],
    ['network', 'network-error'],
    ['invalid JSON', new Response('not json')],
    ['foreign run', gateFor(change, { run_id: 'other' })],
    ['absent run in reply', gateFor(change, { run_id: undefined })],
  ] as const)('allows a local answer after %s with a gap and remedy', async (_, gate) => {
    const { posts } = show(change, gate);
    expect(await screen.findByRole('button', approve)).toBeEnabled();
    expect(screen.getByRole('alert')).toHaveTextContent(
      "Fishhawk couldn't read review evidence. Reload the page to try again.",
    );
    expect(
      screen.queryByText(/partial.go|gate_view_unconfigured|not json|failed to fetch/i),
    ).toBeNull();
    expect(screen.getByText('Review results are unknown.')).toBeVisible();
    expect(posts()).toHaveLength(0);
  });

  it('keeps a concern answerable with a named gap when only its run ID is missing', async () => {
    const { posts, fetchMock } = show({ ...concern, run_id: undefined }, 'network-error');
    expect(await screen.findByText(/couldn't read the run ID/)).toBeVisible();
    expect(screen.getByRole('button', { name: 'Waive concern' })).toBeDisabled();
    fireEvent.change(screen.getByRole('combobox'), { target: { value: 'defect' } });
    fireEvent.change(screen.getByLabelText('What did you check?'), {
      target: { value: 'Ran locally.' },
    });
    expect(screen.getByRole('button', { name: 'Waive concern' })).toBeEnabled();
    expect(screen.queryByText('See all the evidence')).toBeNull();
    expect(paths(fetchMock)).toEqual([]);
    expect(posts()).toEqual([]);
  });

  it.each([
    [{ ...change, run_id: undefined }, /which step/],
    [{ ...change, stage_id: undefined }, /which step/],
    [{ ...concern, concern_id: undefined }, /which concern/],
  ] as const)('requires the target ID for $kind', async (item, reason) => {
    const { posts } = show(item, gateFor(item));
    expect(await screen.findByText(reason)).toBeVisible();
    expect(verbs()).toEqual([]);
    expect(posts()).toEqual([]);
  });
  it.each([
    [{ status: 503, body: {} }, /didn't load/],
    [{ status: 200, body: { state: 'succeeded' } }, /no longer waiting/],
    [{ status: 200, body: null }, /didn't load/],
  ] as const)('keeps answers closed after stage reply %j', async (stage, reason) => {
    const { posts } = show(change, gateFor(change), stage);
    expect(await screen.findByText(reason)).toBeVisible();
    await screen.findByText('Reviewers');
    expect(verbs()).toEqual([]);
    expect(posts()).toEqual([]);
  });
  it.each(['deploy_approval', 'plan_gate'])('does not read the gate for %s', async (kind) => {
    const item = golden.items.find((i) => i.kind === kind)!;
    const { fetchMock } = show(item, gateFor(item), { status: 503, body: {} });
    await screen.findByText("This can't be answered here");
    expect(paths(fetchMock)).toEqual([]);
  });
});

describe.each([change, concern, split, suggestion])(
  'facts before answering $kind ($id)',
  (item) => {
    const row = { ...gateFixtures.concerns.open[0], id: item.concern_id ?? 'open-1' };
    const base = { ...gateFixtures.checks, open: [row] };
    const answer =
      item === change
        ? 'Approve change'
        : item === suggestion
          ? 'Accept suggestion'
          : 'Waive concern';
    it('keeps the question, evidence, four facts, answers and one Evidence link in order', async () => {
      const { fetchMock, posts } = show(item, gateFor(item, { ...base, ...gateFixtures.cut }));
      const button = await screen.findByRole('button', { name: answer });
      const page = button.closest('article')!;
      const ui = within(page);
      const heading = ui.getByRole('heading', { level: 1 });
      expect(heading.textContent).toBe(
        item === change
          ? 'Approve this change?'
          : (item === split ? 'Reviewers disagree. ' : '') +
              `Waive this ${item.context.severity}-severity concern?`,
      );
      const context = ui.getByText(
        item === change
          ? `The change is for ‘${item.title}’.`
          : `${item === suggestion ? 'An automatic check' : 'A reviewer'} raised it about ‘${item.title}’.`,
      );
      const evidence =
        item === change
          ? ui.getByRole('link', { name: 'Open it on GitHub' })
          : ui.getByRole('region', { name: 'The concern' });
      const terms = ui.getAllByRole('term');
      expect(terms.map((t) => t.textContent)).toEqual([
        ...(item === change
          ? ['Biggest risk', 'Not checked', 'Reviewers']
          : item === split
            ? ["Says it's fixed", "Says it isn't", 'Not checked']
            : ['About', 'New evidence', 'Not checked']),
        'Recorded changes',
      ]);
      if (item === change) expect(terms[0].nextSibling).toHaveTextContent(row.note);
      else {
        expect(evidence).toHaveTextContent(item.context.note!);
        expect(page).toHaveTextContent(item.context.category!);
        expect(page.textContent?.split(row.new_evidence)).toHaveLength(2);
      }
      const link = ui.getByRole('link', { name: 'See all the evidence' });
      expect(link).toHaveAttribute('href', `/runs/${item.run_id}/evidence`);
      expect(ui.getAllByRole('link')).toHaveLength(item === change ? 2 : 1);
      const order = [
        heading,
        context,
        evidence,
        ui.getByText(/The pushed version differed/),
        ...terms,
        ui.getByText('Fishhawk recorded one fix-up after that review.'),
        ...(item === suggestion ? [ui.getByText('An agent suggests waiving it')] : []),
        button,
        link,
      ];
      for (const [i, el] of order.entries()) {
        expect(el).toBeVisible();
        if (i)
          expect(
            order[i - 1].compareDocumentPosition(el) & Node.DOCUMENT_POSITION_FOLLOWING,
          ).toBeTruthy();
      }
      expect(page).not.toHaveTextContent(
        /is finished|no concern is open|Live checks pending|Latest isolation path|Suppressed secret matches|claude-opus|second \(security\)|fix-up was pushed/i,
      );
      expect(ui.getAllByText('partial.go')).toHaveLength(1);
      expect(ui.getAllByText('omitted.go')).toHaveLength(1);
      expect(ui.getAllByText(/In round one, at least two files/)).toHaveLength(1);
      expect(ui.getAllByText(/In round two, two files/)).toHaveLength(1);
      expect(page.querySelector('details details')).toBeNull();
      expect(paths(fetchMock)).toEqual([`/v0/runs/${item.run_id}/gate-view`]);
      expect(posts()).toEqual([]);
    });
    it.each([
      ['normal checks', {}, ''],
      [
        'filing failed',
        { live_validation: gateFixtures.problems.live_validation },
        'Fishhawk couldn’t file the live checks.',
      ],
      [
        'incomplete filing',
        { live_validation: { ...base.live_validation, filing_incomplete: true } },
        'Filing the live checks is incomplete.',
      ],
      [
        'fallback',
        { gate_isolation: gateFixtures.problems.gate_isolation },
        'A check ran with fallback isolation.',
      ],
      [
        'refused',
        { gate_isolation: { path: 'container', worst_class: 'refused' } },
        'Fishhawk refused to run a check without isolation.',
      ],
      [
        'suppression gap',
        {
          history_incomplete: true,
          history_gaps: ['diff_secrets_suppressed', 'diff_secrets_suppressed'],
        },
        "Fishhawk couldn't read the count of suppressed secret matches. Reload the page to try again.",
      ],
      [
        'failed fix-up',
        { open: [{ ...row, fixups: [{ sequence: 42, outcome: 'recovered' }] }] },
        'A fix-up failed or made no changes. The concern is still open.',
      ],
    ] as const)('only names the problem for %s', async (name, over, message) => {
      show(item, gateFor(item, { ...base, ...over }));
      const button = await screen.findByRole('button', { name: answer });
      const page = button.closest('article')!;
      expect(page).not.toHaveTextContent(
        /Live checks pending|Latest isolation path|Suppressed secret matches:|#14300/,
      );
      const alerts = within(page).queryAllByRole('alert');
      expect(alerts).toHaveLength(message ? 1 : 0);
      if (message) {
        expect(alerts[0].lastElementChild?.textContent).toBe(
          message + (name === 'suppression gap' ? '' : ' Check the record before deciding.'),
        );
        expect(
          alerts[0].compareDocumentPosition(button) & Node.DOCUMENT_POSITION_FOLLOWING,
        ).toBeTruthy();
      }
    });
  },
);
