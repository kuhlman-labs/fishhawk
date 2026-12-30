import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { App } from '@/App';
import { CSRF_COOKIE_NAME, CSRF_HEADER_NAME } from '@/api/client';
import type { AttentionItem, AttentionList } from '@/api/types';
import { DECISION_VERBS, isDrivePlaneVerb } from '@/attention/decision-verbs';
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
  { itemId = request.id, reply = { status: 200, body: {} } as Reply } = {},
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
afterEach(() => vi.unstubAllGlobals());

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
