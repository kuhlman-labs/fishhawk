import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router';
import type {
  CaptainOffer,
  CaptainRecord,
  CaptainResponse,
  HandoverBrief,
  HandoverBriefPart,
} from '@/api/captain';
import { AuthContext } from '@/auth/auth-context';
import type { DecidedState } from '@/decisions/decision-path';
import { CommandRoute } from './command';

/*
 * The real page over the real client and a stubbed fetch. Nobody signed in
 * here matches the captain, because this page must leave authority to the
 * server.
 */
const REPO = 'acme/app';
const CAPTAIN: CaptainRecord = {
  subject: 'gitlab:someone',
  identity_verified: true,
  claim_verified: null,
  basis: 'assigned',
  assigned_sequence: 5,
  assigned_entry_hash: 'a'.repeat(64),
  assigned_at: '2026-09-20T12:00:00Z',
};
const OFFER: CaptainOffer = {
  successor: 'gitlab:other',
  identity_verified: true,
  offered_by: 'gitlab:someone',
  offer_entry_hash: 'f'.repeat(64),
  offered_sequence: 9,
  offered_at: '2026-09-21T12:00:00Z',
  brief_hash: 'b'.repeat(64),
};
const record = (over: Partial<CaptainResponse> = {}): CaptainResponse => ({
  repo: REPO,
  captain: CAPTAIN,
  pending_offer: null,
  last_captain: null,
  history: [],
  history_total: 1,
  skipped_entries: 0,
  ...over,
});
const part = (
  over: Partial<HandoverBriefPart> & Pick<HandoverBriefPart, 'kind'>,
): HandoverBriefPart => ({ complete: true, truncated: false, omitted_count: 0, ...over });
const brief = (over: Partial<HandoverBrief> = {}): HandoverBrief => ({
  repo: REPO,
  window: { from_sequence: 6, to_sequence: 9, chain_head: 9, basis: 'since_last_handover' },
  sections: [],
  absent: [],
  gaps: [],
  degradations: [],
  gaps_truncated: false,
  gaps_omitted_count: 0,
  brief_hash: 'b'.repeat(64),
  truncated: false,
  ...over,
});
const merges = (over: Partial<HandoverBriefPart>) =>
  brief({ sections: [{ kind: 'what_changed', parts: [part({ kind: 'merges', ...over })] }] });

interface Reply {
  status?: number;
  body: unknown;
}

function stub({
  captain = { body: record() },
  summary = { body: brief() },
  answer = { body: { repo: REPO, event: {}, captain: CAPTAIN, pending_offer: null } },
}: { captain?: Reply; summary?: Reply; answer?: Reply | Promise<Reply> | 'drop' } = {}) {
  const sent = async () => {
    if (answer === 'drop') throw new TypeError('network');
    return answer;
  };
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const { pathname } = new URL(String(input), 'http://x');
    const reply =
      init?.method === 'POST' ? await sent() : pathname === '/v0/captain' ? captain : summary;
    return Response.json(reply.body, { status: reply.status ?? 200 });
  });
  vi.stubGlobal('fetch', fetchMock);
  return {
    posts: () =>
      fetchMock.mock.calls
        .filter(([, init]) => init?.method === 'POST')
        .map(([url, init]) => ({
          path: String(url),
          csrf: (init?.headers as Record<string, string>)['X-CSRF-Token'],
          body: JSON.parse(String(init?.body)) as unknown,
        })),
  };
}

function Landed() {
  const { pathname, state } = useLocation();
  return (
    <p>
      at {pathname}: {(state as DecidedState | null)?.decided}
    </p>
  );
}

async function open(login = 'octo') {
  render(
    <AuthContext.Provider
      value={{
        status: 'authenticated',
        user: { id: 'u', github_login: login, name: login, email: null, account_id: null },
        reload: async () => {},
        signOut: async () => {},
      }}
    >
      <MemoryRouter initialEntries={['/repos/acme/app/command']}>
        <Routes>
          <Route path="/repos/:owner/:name/command" element={<CommandRoute />} />
          <Route path="*" element={<Landed />} />
        </Routes>
      </MemoryRouter>
    </AuthContext.Provider>,
  );
  await waitFor(() => expect(screen.queryByText(/^(Loading|Checking)/)).toBeNull());
}

const verb = (name: string) =>
  document.querySelector<HTMLButtonElement>(`[data-captain-verb="${name}"]`);
const press = (name: string) => fireEvent.click(verb(name)!);
const verbs = () =>
  [...document.querySelectorAll('[data-captain-verb]')].map((b) =>
    b.getAttribute('data-captain-verb'),
  );
const nameSuccessor = (value: string) =>
  fireEvent.change(screen.getByLabelText('Who should be captain next?'), { target: { value } });
const valueOf = (label: string) =>
  screen.getByText(label, { selector: 'dt' }).parentElement!.querySelector('dd')!;

beforeEach(() => {
  vi.spyOn(document, 'cookie', 'get').mockReturnValue('__Host-csrf=token-1');
});
afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe('the record decides which answers exist', () => {
  it.each([
    ['a captain', record(), 'Hand over command of acme/app?', ['offer', 'relinquish']],
    [
      'an offer',
      record({ pending_offer: OFFER }),
      'Hand command to other?',
      ['accept', 'withdraw', 'offer', 'relinquish'],
    ],
    ['nobody', record({ captain: null }), 'Take command of acme/app?', ['claim']],
    [
      'nobody, with an offer',
      record({ captain: null, pending_offer: OFFER }),
      'Hand command to other?',
      ['accept', 'withdraw', 'claim'],
    ],
  ])('with %s', async (_, body, title, expected) => {
    stub({ captain: { body } });
    await open('nobody-in-the-record');
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent(title);
    expect(verbs()).toEqual(expected);
    // Authority is the server's: nothing is off because of who is signed in.
    if (verb('offer')) nameSuccessor('gitlab:x');
    for (const name of expected) expect(verb(name)).toBeEnabled();
  });

  it('gives a matching login the same answers, and only adds a hint', async () => {
    stub({ captain: { body: record({ pending_offer: OFFER }) } });
    await open('other');
    expect(screen.getByText(/other \(you\)/)).toBeInTheDocument();
    expect(verbs()).toEqual(['accept', 'withdraw', 'offer', 'relinquish']);
  });

  it('gives no answers when the record could not be read', async () => {
    stub({ captain: { status: 500, body: { error: 'internal', message: 'down' } } });
    await open();
    expect(screen.getByRole('alert')).toHaveTextContent('nothing can be changed here');
    expect(verbs()).toEqual([]);
    // The summary is its own read.
    expect(valueOf('Merged')).toBeInTheDocument();
  });

  it('gives no answers when the server keeps no record', async () => {
    stub({ captain: { status: 501, body: { error: 'captain_unconfigured', message: 'x' } } });
    await open();
    expect(screen.getByText(/doesn't keep a captain record/)).toBeInTheDocument();
    expect(verbs()).toEqual([]);
  });

  it('says what the record leaves uncertain', async () => {
    stub({
      captain: {
        body: record({
          skipped_entries: 1,
          pending_offer: { ...OFFER, successor: 'ops', identity_verified: false },
        }),
      },
    });
    await open();
    expect(screen.getByText(/One captain entry couldn't be read/)).toBeInTheDocument();
    expect(screen.getByText(/can't confirm who ops is/)).toBeInTheDocument();
  });
});

describe('answers', () => {
  it.each([
    ['accept', { pending_offer: OFFER }, 'someone is now captain. Earlier confirmations'],
    ['withdraw', { pending_offer: OFFER }, 'Withdrew the offer. The captain has not changed.'],
    ['relinquish', {}, 'Stepped down. Nobody is captain of acme/app now. Earlier confirmations'],
    ['claim', { captain: null }, 'someone is now captain. Earlier confirmations'],
  ])('%s sends only the repository, then confirms it', async (name, over, message) => {
    const s = stub({ captain: { body: record(over) } });
    await open();
    press(name);
    expect(await screen.findByText(/^at \/repos\/acme\/app:/)).toHaveTextContent(message);
    expect(s.posts()).toEqual([
      { path: `/v0/captain/${name}`, csrf: 'token-1', body: { repo: REPO } },
    ]);
  });

  it('offers command only once someone is named', async () => {
    const s = stub();
    await open();
    expect(verb('offer')).toBeDisabled();
    expect(screen.getByText('Say who should be captain next first.')).toBeInTheDocument();
    nameSuccessor('   ');
    expect(verb('offer')).toBeDisabled();
    nameSuccessor(' gitlab:next ');
    press('offer');
    expect(await screen.findByText(/^at /)).toHaveTextContent(
      "Offered command to next. The captain doesn't change until they accept.",
    );
    expect(s.posts()).toEqual([
      {
        path: '/v0/captain/offer',
        csrf: 'token-1',
        body: { repo: REPO, successor: 'gitlab:next' },
      },
    ]);
  });

  it('sends one answer, and claims nothing until the server accepts it', async () => {
    let accept!: (reply: Reply) => void;
    const s = stub({
      captain: { body: record({ pending_offer: OFFER }) },
      answer: new Promise<Reply>((done) => (accept = done)),
    });
    await open();
    press('accept');
    press('accept');
    press('withdraw');
    await waitFor(() => expect(verb('accept')).toBeDisabled());
    expect(s.posts()).toHaveLength(1);
    expect(screen.queryByText(/now captain/)).toBeNull();
    accept({ body: { repo: REPO, event: {}, captain: CAPTAIN, pending_offer: null } });
    expect(await screen.findByText(/now captain/)).toBeInTheDocument();
  });
});

describe('refusals', () => {
  it.each([
    ['relinquish', {}, 403, 'captain_not_captain', 'the server says that is not you'],
    ['withdraw', { pending_offer: OFFER }, 403, 'captain_not_offerer', 'Only the person who made'],
    [
      'accept',
      { pending_offer: OFFER },
      403,
      'captain_offer_successor_mismatch',
      'Only the person named in the offer',
    ],
    ['accept', { pending_offer: OFFER }, 403, 'captain_agent_identity_refused', 'Only a person'],
    ['claim', { captain: null }, 403, 'captain_predicate_rejected', "approval rules don't let you"],
    ['claim', { captain: null }, 422, 'captain_predicate_undeterminable', "couldn't work out"],
    ['claim', { captain: null }, 418, 'captain_brand_new', 'server says no'],
  ])('%s: %s %i %s keeps the answers', async (name, over, status, error, sentence) => {
    stub({
      captain: { body: record(over) },
      answer: { status, body: { error, message: 'server says no' } },
    });
    await open();
    press(name);
    const alert = await screen.findByText(new RegExp(sentence));
    expect(alert.closest('[role="alert"]')).toHaveTextContent('Your answer was not recorded.');
    expect(alert.closest('[role="alert"]')).toHaveTextContent(error);
    expect(verb(name)).toBeEnabled();
  });

  it.each([
    ['accept', { pending_offer: OFFER }, 409, 'captain_no_offer', 'The offer is gone.'],
    ['relinquish', {}, 409, 'captain_no_captain', 'Nobody is captain now.'],
    ['claim', { captain: null }, 409, 'captain_exists', 'Someone is already captain.'],
    ['accept', { pending_offer: OFFER }, 501, 'captain_unconfigured', "doesn't keep a captain"],
  ])('%s: %s %i %s ends the question', async (name, over, status, error, sentence) => {
    stub({ captain: { body: record(over) }, answer: { status, body: { error, message: 'x' } } });
    await open();
    press(name);
    expect(await screen.findByText(new RegExp(sentence))).toBeInTheDocument();
    expect(verbs()).toEqual([]);
  });

  it('refuses to offer command to the present captain', async () => {
    stub({ answer: { status: 409, body: { error: 'captain_self_handover', message: 'x' } } });
    await open();
    nameSuccessor('gitlab:someone');
    press('offer');
    expect(await screen.findByText(/already captain/)).toBeInTheDocument();
    expect(screen.getByLabelText('Who should be captain next?')).toHaveValue('gitlab:someone');
  });

  it('does not guess when the connection drops', async () => {
    stub({ answer: 'drop' });
    await open();
    press('relinquish');
    expect(await screen.findByText(/Couldn't confirm that your answer/)).toBeInTheDocument();
    expect(verbs()).toEqual([]);
  });
});

describe('the summary recorded with an offer', () => {
  async function show(over: Partial<CaptainOffer>, summary?: Reply) {
    stub({ captain: { body: record({ pending_offer: { ...OFFER, ...over } }) }, summary });
    await open();
  }

  it('says when it is the same', async () => {
    await show({});
    expect(screen.getByText(/the same as when this was offered/)).toBeInTheDocument();
  });
  it('says when things have changed', async () => {
    await show({ brief_hash: 'c'.repeat(64) });
    expect(screen.getByText(/Things have changed since/)).toBeInTheDocument();
  });
  it('never claims a match for an offer recorded without one', async () => {
    await show({ brief_unavailable: true });
    expect(screen.getByText(/couldn't record a summary when this was offered/)).toBeTruthy();
    expect(screen.queryByText(/the same as/)).toBeNull();
  });
  it('says when an older offer has none', async () => {
    await show({ brief_hash: undefined });
    expect(screen.getByText(/This offer has no recorded summary/)).toBeInTheDocument();
  });
  it('says when it cannot compare', async () => {
    await show({}, { status: 503, body: { error: 'handover_brief_unavailable', message: 'x' } });
    expect(screen.getByText(/can't say whether anything changed/)).toBeInTheDocument();
  });
});

describe('what the next captain should know', () => {
  const item = {
    category: 'pr_merged',
    source_sequence: 17,
    source_entry_hash: 'e',
    run_id: 'run-1',
    at: '2026-09-21T00:00:00Z',
    headline: '<b>feat: add bridge</b>',
  };
  async function show(body: HandoverBrief) {
    stub({ summary: { body } });
    await open();
  }

  it('lists what was read, with agent text as text', async () => {
    await show(merges({ items: [item] }));
    expect(valueOf('Merged')).toHaveTextContent('One: show the list');
    expect(screen.getByRole('link', { name: '<b>feat: add bridge</b>' })).toHaveAttribute(
      'href',
      '/runs/run-1',
    );
  });

  it('links work and campaigns, with their state in words', async () => {
    const created_at = '2026-09-22T00:00:00Z';
    await show(
      brief({
        sections: [
          {
            kind: 'in_flight',
            parts: [
              part({
                kind: 'runs',
                in_flight: [
                  { kind: 'run', id: 'r1', state: 'awaiting_human', ref: 'issue:4', created_at },
                ],
              }),
              part({
                kind: 'campaigns',
                in_flight: [
                  { kind: 'campaign', id: 'c1', state: 'odd', ref: 'issue:7', created_at },
                ],
              }),
            ],
          },
        ],
      }),
    );
    expect(screen.getByRole('link', { name: 'Issue #4' })).toHaveAttribute('href', '/runs/r1');
    expect(screen.getByRole('link', { name: 'Epic #7' })).toHaveAttribute('href', '/campaigns/c1');
    expect(valueOf('Work in progress')).toHaveTextContent('Needs a person');
    expect(valueOf('Campaigns in progress')).toHaveTextContent('Unknown state');
  });

  it('says none only for a part that was read', async () => {
    await show(merges({ items: [] }));
    expect(valueOf('Merged')).toHaveTextContent('None');
    // The server left the others out altogether.
    expect(valueOf('Waiting for a decision')).toHaveTextContent(
      'Unknown. The summary left it out.',
    );
  });

  it('never reads a failed part as none', async () => {
    await show(merges({ items: [], unavailable: true, unavailable_reason: 'digest_read_failed' }));
    expect(valueOf('Merged')).toHaveTextContent("Unknown. It couldn't be read.digest_read_failed");
    expect(valueOf('Merged')).not.toHaveTextContent('None');
  });

  it('counts what a long list leaves out', async () => {
    await show(merges({ items: [item], truncated: true, complete: false, omitted_count: 7 }));
    expect(valueOf('Merged')).toHaveTextContent('Eight: show the list');
    expect(valueOf('Merged')).toHaveTextContent('Seven more are not in this list.');
  });

  it.each([
    [[item], 'At least one'],
    [[], 'Unknown. The list is incomplete.'],
  ])('gives no exact count for a list cut without one', async (items, text) => {
    await show(merges({ items, truncated: true, complete: false }));
    expect(valueOf('Merged')).toHaveTextContent(text);
  });

  it('says in the open that the summary is incomplete, and lists why', async () => {
    await show(
      brief({
        truncated: true,
        gaps: [{ kind: 'source_entry_missing', sequence: 22 }],
        gaps_omitted_count: 3,
        gaps_truncated: true,
        degradations: [{ kind: 'campaign_read_failed', part: 'campaigns' }],
        absent: [{ section: 'charter_revision', reason: 'no source on main', anchor: '#1' }],
      }),
    );
    const alert = screen.getByRole('alert');
    expect(alert).toHaveTextContent('Part of it could not be read.');
    expect(alert).toHaveTextContent('Four record entries could not be matched.');
    expect(alert).toHaveTextContent('too long to show in full');
    expect(alert.closest('details')).toBeNull();
    expect(screen.getByRole('link', { name: 'Check the record' })).toHaveAttribute(
      'href',
      '/record?repo=acme%2Fapp',
    );
    const missing = screen.getByText('What is missing').closest('details')!;
    expect(missing).toHaveTextContent('source entry missing at record entry 22');
    expect(missing).toHaveTextContent('campaign read failed (campaigns)');
    expect(missing).toHaveTextContent('charter revision: no source on main');
  });

  it.each([
    [503, 'handover_brief_unavailable', /summary for the next captain didn't load/],
    [501, 'handover_brief_unconfigured', /isn't set up to make a summary/],
  ])('a %i %s is stated, and the answers stay', async (status, error, message) => {
    stub({ summary: { status, body: { error, message: 'why' } } });
    await open();
    expect(screen.getByText(message)).toBeInTheDocument();
    expect(verb('relinquish')).toBeEnabled();
  });
});
