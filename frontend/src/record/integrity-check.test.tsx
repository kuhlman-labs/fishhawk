import { afterEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { IntegrityCheck } from './integrity-check';

/*
 * Runs the real client, the real verifyExportChain and the real component over
 * a stubbed fetch that serves Export v1 bodies.
 */
const RUN = '11111111-1111-4111-8111-111111111111';
const [H1, H2, OTHER] = ['a', 'b', 'd'].map((c) => c.repeat(64));

const entry = (
  sequence: number,
  prev: string | null,
  hash: string,
  runId: string | null = RUN,
) => ({
  id: `e${sequence}`,
  sequence,
  run_id: runId,
  stage_id: null,
  ts: '2026-09-19T00:00:00Z',
  category: 'run_created',
  actor_kind: 'user',
  actor_subject: 'octo',
  payload: {},
  prev_hash: prev,
  entry_hash: hash,
});
const KEY = {
  public_key: 'AAAA',
  issued_at: '2026-09-01T00:00:00Z',
  expires_at: '2026-12-01T00:00:00Z',
};
const body = (entries: ReturnType<typeof entry>[], key: object | null = KEY, id = RUN) =>
  JSON.stringify({
    schema: 'v1',
    exported_at: '2026-09-20T12:00:00Z',
    runs: { [id]: { ...(key && { signing_key: key }), audit_entries: entries } },
  });
const CLEAN = body([entry(1, null, H1), entry(2, H1, H2)]);
const BROKEN = body([entry(1, null, H1), entry(2, OTHER, H2)]);

interface Answer {
  body?: string;
  complete?: string | null;
  next?: string;
  status?: number;
}
function stub(...answers: Answer[]) {
  const mock = vi.fn<(url: string) => Promise<Response>>(async () => {
    const {
      body: b = CLEAN,
      complete = 'true',
      next,
      status = 200,
    } = answers[Math.min(mock.mock.calls.length, answers.length) - 1];
    const headers: Record<string, string> = {};
    if (complete !== null) headers['X-Fishhawk-Export-Complete'] = complete;
    if (next) headers['X-Fishhawk-Export-Next-Cursor'] = next;
    return new Response(b, { status, headers });
  });
  vi.stubGlobal('fetch', mock);
  return mock;
}
async function check(...answers: Answer[]) {
  const mock = stub(...answers);
  const view = render(
    <MemoryRouter>
      <IntegrityCheck repo="acme/app" />
    </MemoryRouter>,
  );
  fireEvent.click(screen.getByRole('button', { name: 'Check for tampering' }));
  await screen.findByRole('button', { name: 'Check again' });
  return { mock, text: () => view.container.textContent ?? '' };
}
const NO_BROKEN = /no broken links/;

afterEach(() => vi.unstubAllGlobals());

describe('<IntegrityCheck>', () => {
  it('says nothing was checked until someone asks', () => {
    const mock = stub({});
    render(
      <MemoryRouter>
        <IntegrityCheck />
      </MemoryRouter>,
    );
    expect(screen.getByText(/Not checked for tampering since/)).toBeInTheDocument();
    expect(mock).not.toHaveBeenCalled();
  });

  it('says what it compared, and never that the record is unchanged', async () => {
    const { mock, text } = await check({});
    expect(String(mock.mock.calls[0][0])).toBe('/v0/audit/export?repo=acme%2Fapp&limit=25');
    expect(text()).toMatch(NO_BROKEN);
    expect(text()).toContain('Compared two entries in one chain in acme/app');
    expect(text()).toContain('everything your account can export');
    expect(text()).toContain("doesn't recompute hashes or verify signatures");
    expect(text()).toContain('fishhawk-verify');
    expect(text()).not.toMatch(/intact|not tampered|anchor|checkpoint|signatures verified/i);
  });

  it('names a broken link and links to its entry', async () => {
    const { text } = await check({ body: BROKEN });
    expect(screen.getByRole('alert')).toHaveTextContent('one broken link found');
    expect(screen.getByRole('link', { name: 'Entry 2' })).toHaveAttribute(
      'href',
      `/record/runs/${RUN}/2`,
    );
    expect(text()).not.toMatch(NO_BROKEN);
  });

  it('links a broken entry without a run to its own page', async () => {
    const id = '00000000-0000-0000-0000-000000000000';
    await check({ body: body([entry(3, OTHER, H1, null)], null, id) });
    expect(screen.getByRole('link', { name: 'Entry 3' })).toHaveAttribute(
      'href',
      '/record/entries/3?category=run_created',
    );
  });

  it('checks nothing when the body is not Export v1', async () => {
    const { text } = await check({
      body: '{"schema":"v2","exported_at":"2026-09-20T12:00:00Z","runs":{}}',
    });
    expect(screen.getByRole('alert')).toHaveTextContent('was not checked');
    expect(text()).not.toMatch(NO_BROKEN);
  });

  it.each([null, 'false', 'TRUE'])(
    'treats a completeness header of %s as partial',
    async (complete) => {
      const { text } = await check({ complete });
      expect(text()).toContain("didn't confirm that this is everything");
      expect(text()).not.toContain('everything your account can export');
    },
  );

  it('knows nothing after a failed read', async () => {
    const { text } = await check({
      status: 503,
      body: '{"error":{"code":"audit_unavailable","message":"audit store down"}}',
    });
    expect(screen.getByRole('alert')).toHaveTextContent('nothing is known about tampering');
    expect(screen.getByRole('alert')).toHaveTextContent('audit store down');
    expect(text()).not.toMatch(NO_BROKEN);
  });

  it('reports no entries as nothing to compare', async () => {
    const { text } = await check({ body: body([]) });
    expect(text()).toContain('there were no entries to compare');
    expect(text()).not.toMatch(NO_BROKEN);
  });

  it('shows missing and expired signing keys', async () => {
    const missing = await check({ body: body([entry(1, null, H1)], null) });
    expect(missing.text()).toContain('Chains without a signing key: 1.');
    vi.unstubAllGlobals();
    document.body.innerHTML = '';
    const old = await check({
      body: body([entry(1, null, H1)], { ...KEY, expires_at: '2026-09-02T00:00:00Z' }),
    });
    expect(old.text()).toContain('Chains whose signing key has expired: 1.');
  });

  it('continues with older work, and keeps a problem it already found', async () => {
    const { mock, text } = await check(
      { body: BROKEN, complete: 'false', next: 'c2' },
      { body: CLEAN },
    );
    expect(text()).toContain('Older work was not checked.');
    fireEvent.click(screen.getByRole('button', { name: 'Check older work' }));
    await screen.findByText(/everything your account can export/);
    expect(String(mock.mock.calls[1][0])).toContain('cursor=c2');
    expect(text()).toContain('Compared four entries in two chains');
    expect(screen.getByRole('alert')).toHaveTextContent('one broken link found');
  });

  it('says when the next part could not be read', async () => {
    await check({ complete: 'false', next: 'c2' }, { status: 500, body: 'no' });
    fireEvent.click(screen.getByRole('button', { name: 'Check older work' }));
    expect(await screen.findByRole('alert')).toHaveTextContent("wasn't checked");
    expect(screen.getByText('Compared', { exact: false })).toHaveTextContent('Older work was not');
  });
});
