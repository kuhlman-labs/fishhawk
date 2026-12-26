import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router';
import type { CaptainRecord, CaptainResponse, RepoDelegation } from '@/api/captain';
import type { RepoEconomics, RepoHealth, RepoPosture, RepoThroughput } from '@/api/types';
import { AuthContext } from '@/auth/auth-context';
import { RepositoryRoute } from './repository';

/*
 * The real page over the real client. The figures and rules come from the wire
 * bodies that the backend's own tests pin (testdata/wire/repodash_*.json), so a
 * renamed field fails here. Variants change those; none is written by hand.
 */
const golden = <T,>(name: string) =>
  JSON.parse(
    readFileSync(resolve(__dirname, `../../../testdata/wire/repodash_${name}.json`), 'utf8'),
  ) as T;
const throughput = (over: Partial<RepoThroughput> = {}) => ({
  ...golden<RepoThroughput>('throughput'),
  ...over,
});
const economics = (over: Partial<RepoEconomics> = {}) => ({
  ...golden<RepoEconomics>('economics'),
  ...over,
});
const health = (over: Partial<RepoHealth> = {}) => ({ ...golden<RepoHealth>('health'), ...over });
const posture = (over: Partial<RepoPosture> = {}) => ({
  ...golden<RepoPosture>('posture'),
  ...over,
});

const SEATED: CaptainRecord = {
  subject: 'github:octo',
  identity_verified: true,
  claim_verified: null,
  basis: 'assigned',
  assigned_sequence: 41,
  assigned_entry_hash: 'a'.repeat(64),
  assigned_at: '2026-09-20T12:00:00Z',
};
const captain = (over: Partial<CaptainResponse> = {}): CaptainResponse => ({
  repo: 'acme/app',
  captain: SEATED,
  pending_offer: null,
  last_captain: null,
  history: [],
  history_total: 1,
  skipped_entries: 0,
  ...over,
});
const delegation = (over: Partial<RepoDelegation> = {}): RepoDelegation => ({
  repo: 'acme/app',
  source: 'ref',
  schema_major: 2,
  content_hash: 'v',
  workflows: [
    {
      id: 'feature_change',
      autonomy: 'high',
      matrix: [
        { action: 'approve', mode: 'auto', condition: 'clean_dual_approval', source: 'tier' },
        { action: 'fixup', mode: 'gated', source: 'tier' },
        { action: 'retry', mode: 'gated', source: 'tier' },
        { action: 'waive', mode: 'gated', source: 'tier' },
        { action: 'merge', mode: 'gated', source: 'tier' },
      ],
      content_hash: 'f',
    },
    { id: 'release', matrix: [], content_hash: 'r' },
  ],
  confirmation: { captain: 'github:octo', seat_sequence: 5, unconfirmed_workflows: [] },
  ...over,
});

const FAIL = Symbol('fail');
const PATHS: Record<string, string> = {
  '/v0/captain': 'captain',
  '/v0/repos/acme/app/delegation': 'delegation',
  '/v0/repos/acme/app/throughput': 'throughput',
  '/v0/repos/acme/app/economics': 'economics',
  '/v0/repos/acme/app/health': 'health',
  '/v0/repos/acme/app/posture': 'posture',
};

function stub(over: Record<string, unknown> = {}, refusal = { status: 500, error: 'internal' }) {
  const bodies: Record<string, unknown> = {
    captain: captain(),
    delegation: delegation(),
    throughput: throughput(),
    economics: economics(),
    health: health(),
    posture: posture(),
    ...over,
  };
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const key = PATHS[new URL(String(input), 'http://x').pathname];
    const body = bodies[key];
    return body === FAIL || !key
      ? Response.json({ error: refusal.error, message: `${key} is down` }, refusal)
      : Response.json(body);
  });
  vi.stubGlobal('fetch', fetchMock);
  return fetchMock;
}

function Where() {
  const { pathname, search, hash } = useLocation();
  return <p data-testid="where">{pathname + search + hash}</p>;
}

function open(path = '/repos/acme/app', login = 'someone', state?: unknown) {
  return render(
    <AuthContext.Provider
      value={{
        status: 'authenticated',
        user: { id: 'u', github_login: login, name: login, email: null, account_id: null },
        reload: async () => {},
        signOut: async () => {},
      }}
    >
      <MemoryRouter initialEntries={[{ ...split(path), state }]}>
        <Where />
        <Routes>
          <Route path="/repos/:owner/:name" element={<RepositoryRoute />} />
          <Route path="*" element={null} />
        </Routes>
      </MemoryRouter>
    </AuthContext.Provider>,
  );
}

function split(path: string) {
  const { pathname, search, hash } = new URL(path, 'http://x');
  return { pathname, search, hash };
}

const settled = () => waitFor(() => expect(screen.queryByText(/^(Loading|Checking)/)).toBeNull());
/** The value beside a label. */
const valueOf = (label: string) =>
  screen.getByText(label, { selector: 'dt' }).parentElement!.querySelector('dd')!.textContent;

afterEach(() => vi.unstubAllGlobals());

describe('the page', () => {
  it('says who is captain, what agents may do, the results and the rules', async () => {
    const fetchMock = stub();
    open();
    await settled();
    expect(screen.getByRole('heading', { level: 1, name: 'acme/app' })).toBeInTheDocument();
    expect(screen.getByText(/octo is captain, since/)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Hand over command' })).toHaveAttribute(
      'href',
      '/repos/acme/app/command',
    );
    expect(screen.getAllByRole('heading', { level: 2 }).map((h) => h.textContent)).toEqual([
      'What agents may do without a person',
      'Results since Sep 7',
      'Rules in force',
    ]);
    expect(valueOf('Approve work')).toBe(
      'Yes, when every reviewer approves and no concern is open.For feature change' +
        'No. A person decides.For release',
    );
    expect(valueOf('Merge')).toBe('No. A person decides.');
    expect(screen.getByText('The captain has confirmed these limits.')).toBeInTheDocument();
    expect(screen.queryByRole('alert')).toBeNull();
    // The period on screen is the one asked for.
    const urls = fetchMock.mock.calls.map(([url]) => String(url));
    for (const read of ['throughput', 'economics', 'health']) {
      expect(urls).toContain(`/v0/repos/acme/app/${read}?weeks=2`);
    }
    // Reads the rules on the default branch, never an older copy.
    expect(urls).toContain('/v0/repos/acme/app/delegation');
    expect(urls).not.toContain('/v0/runs');
  });

  it.each([
    ['captain', /can't say who is in command/],
    ['delegation', /can't say what agents may do alone/],
    ['throughput', /Figures for shipped work and waiting times didn't load/],
    ['economics', /Figures for spending didn't load/],
    ['health', /Figures for checks didn't load/],
    ['posture', /can't say what is in force/],
  ])('keeps the rest when the %s read fails', async (read, message) => {
    stub({ [read]: FAIL });
    open();
    await settled();
    expect(screen.getAllByRole('alert')).toHaveLength(1);
    expect(screen.getByRole('alert')).toHaveTextContent(message);
    expect(screen.getAllByRole('heading', { level: 2 })).toHaveLength(3);
  });

  it('says who can give access when every read is refused', async () => {
    stub(Object.fromEntries(Object.values(PATHS).map((k) => [k, FAIL])), {
      status: 403,
      error: 'repo_forbidden',
    });
    open();
    await waitFor(() =>
      expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent("You can't see acme/app"),
    );
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('confirms what was just recorded', async () => {
    stub();
    open('/repos/acme/app', 'someone', { decided: 'Offered command to hubot.' });
    await settled();
    expect(screen.getByText('Offered command to hubot.')).toBeInTheDocument();
  });
});

describe('old links', () => {
  it.each([
    ['?tab=record', '/record?repo=acme%2Fapp'],
    ['?tab=record&from=mail&repo=other%2Fone#top', '/record?from=mail&repo=acme%2Fapp#top'],
    ['?tab=bridge', '/repos/acme/app/command'],
    ['?tab=bridge&from=mail#offer', '/repos/acme/app/command?from=mail#offer'],
  ])('sends %s to %s without reading anything', async (query, to) => {
    const fetchMock = stub();
    open(`/repos/acme/app${query}`);
    await waitFor(() => expect(screen.getByTestId('where')).toHaveTextContent(to));
    expect(screen.getByTestId('where').textContent).toBe(to);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it.each(['?tab=', '?tab=other'])('keeps %s on this page', async (query) => {
    stub();
    open(`/repos/acme/app${query}`);
    await settled();
    expect(screen.getByRole('heading', { level: 1, name: 'acme/app' })).toBeInTheDocument();
  });
});

describe('captain', () => {
  async function show(over: Partial<CaptainResponse>, login?: string) {
    stub({ captain: captain(over) });
    open('/repos/acme/app', login);
    await settled();
  }

  it('marks a matching login, as a hint', async () => {
    await show({}, 'octo');
    expect(screen.getByText(/octo \(you\) is captain/)).toBeInTheDocument();
  });

  it('says when an identity or an approval check is missing, separately', async () => {
    await show({ captain: { ...SEATED, subject: 'ops-token', identity_verified: false } });
    expect(screen.getByText(/can't confirm who this is/)).toBeInTheDocument();
    expect(screen.queryByText(/without an approval check/)).toBeNull();
  });

  it('says when command was taken without an approval check', async () => {
    await show({ captain: { ...SEATED, basis: 'claimed', claim_verified: false } });
    expect(screen.getByText(/without an approval check/)).toBeInTheDocument();
    expect(screen.queryByText(/can't confirm who this is/)).toBeNull();
  });

  it('raises neither doubt for a checked claim', async () => {
    await show({ captain: { ...SEATED, basis: 'claimed', claim_verified: true } });
    expect(screen.queryByText(/without an approval check|can't confirm who/)).toBeNull();
  });

  it.each([
    ['github:former', 'The last captain was former.'],
    [null, 'There has never been one.'],
  ])('says when nobody is captain (last: %s)', async (last, sentence) => {
    await show({ captain: null, last_captain: last });
    expect(screen.getByText(/Nobody is captain/)).toHaveTextContent(sentence);
    expect(screen.getByRole('link', { name: 'Take command' })).toBeInTheDocument();
  });

  it('says when part of the record could not be read', async () => {
    await show({ skipped_entries: 2 });
    expect(screen.getByRole('alert')).toHaveTextContent(
      "Two captain entries couldn't be read, so this may be out of date.",
    );
  });

  it('says when this server keeps no record', async () => {
    stub({ captain: FAIL }, { status: 501, error: 'captain_unconfigured' });
    open();
    await settled();
    expect(screen.getByText(/doesn't keep a captain record/)).toBeInTheDocument();
    expect(screen.queryByRole('alert')).toBeNull();
  });
});

describe('confirmation of agent limits', () => {
  const CONFIRMED = 'The captain has confirmed these limits.';

  // The list is empty in both, exactly as when everything is confirmed.
  it.each([
    ['is missing', undefined],
    [
      'could not be read',
      {
        captain: 'github:octo',
        seat_sequence: 5,
        unconfirmed_workflows: [],
        unavailable: 'chain_read_failed',
      },
    ],
  ])('never reads as confirmed when it %s', async (_, confirmation) => {
    stub({ delegation: delegation({ confirmation }) });
    open();
    await settled();
    expect(screen.getByRole('alert')).toHaveTextContent(
      "Fishhawk can't say whether the captain has confirmed these limits.",
    );
    expect(screen.queryByText(CONFIRMED)).toBeNull();
  });

  it('names the kinds of work that are not confirmed', async () => {
    stub({
      delegation: delegation({
        confirmation: {
          captain: 'github:octo',
          seat_sequence: 5,
          unconfirmed_workflows: ['feature_change'],
        },
      }),
    });
    open();
    await settled();
    expect(screen.getByRole('alert')).toHaveTextContent(
      "The captain hasn't confirmed the limits for one kind of work: feature change.",
    );
  });

  it('does not say confirmed when there is no captain', async () => {
    stub({
      delegation: delegation({
        confirmation: { captain: null, seat_sequence: 0, unconfirmed_workflows: [] },
      }),
    });
    open();
    await settled();
    expect(screen.getByText('There is no captain to confirm these limits.')).toBeInTheDocument();
    expect(screen.queryByText(CONFIRMED)).toBeNull();
  });
});

describe('results', () => {
  async function show(over: Record<string, unknown>) {
    stub(over);
    open();
    await settled();
  }

  it('shows the figures the server reported', async () => {
    await show({});
    expect(valueOf('Changes shipped')).toBe('1');
    expect(valueOf('Usual wait for people')).toBe('30 min');
    expect(valueOf('Passed acceptance checks')).toBe('1 of 1');
    expect(valueOf('Spent')).toBe('$4.00');
    expect(valueOf('Usual time from start to merge')).toBe('5 h, from 1 of the changes.');
    expect(valueOf('Plans approved the first time')).toBe('1 of 1');
    expect(valueOf('Work that needed a fix')).toBe('1 of 2');
    expect(valueOf('Steps that failed')).toBe('1');
    expect(valueOf('Cost per shipped change')).toBe('$4.00');
    expect(valueOf('Budgets')).toBe('$12.50 of $50.00 spent on feature change this week.');
  });

  it('shows a failed read as unknown, never as zero', async () => {
    await show({ throughput: FAIL, economics: FAIL, health: FAIL });
    for (const label of [
      'Changes shipped',
      'Usual wait for people',
      'Passed acceptance checks',
      'Spent',
      'Steps that failed',
      'Budgets',
    ]) {
      expect(valueOf(label)).toBe('Unknown');
    }
    expect(screen.getByRole('heading', { name: 'Results' })).toBeInTheDocument();
    expect(screen.getByText(/hasn't said which period/)).toBeInTheDocument();
  });

  it('does not turn missing samples into a rate or a zero', async () => {
    const noWait = throughput({ cycle_time_samples: 0, cycle_time_excluded: 2, merged_changes: 0 });
    delete noWait.wait_on_human;
    await show({
      throughput: noWait,
      economics: {},
      health: health({ plan_approval_samples: 0, acceptance_samples: 0, runs_considered: 0 }),
    });
    expect(valueOf('Changes shipped')).toBe('0');
    expect(valueOf('Usual wait for people')).toBe('Not recorded');
    expect(valueOf('Passed acceptance checks')).toBe('None checked');
    expect(valueOf('Spent')).toBe('Not recorded');
    expect(valueOf('Cost per shipped change')).toBe('Not recorded');
    expect(valueOf('Usual time from start to merge')).toBe(
      'Not recorded. 2 left out: no merge time recorded.',
    );
    expect(document.body.textContent).not.toMatch(/NaN|0%|\$0/);
  });

  it('shows failed and undecided acceptance checks beside the passed ones', async () => {
    await show({
      health: health({
        acceptance_samples: 6,
        acceptance_passed: 3,
        acceptance_failed: 1,
        acceptance_undecidable: 1,
        acceptance_not_validated: 1,
      }),
    });
    expect(valueOf('Passed acceptance checks')).toBe('3 of 6');
    expect(valueOf('Acceptance checks')).toBe(
      "3 passed, 1 failed, 1 couldn't be decided, 1 had nothing checked",
    );
  });

  it.each([
    ['throughput', () => throughput({ truncated: true })],
    ['health', () => health({ truncated: true })],
    ['economics', () => economics({ truncated: true })],
    ['economics', () => ({ truncated: true })],
  ])('says the figures are incomplete when the %s count was cut short', async (read, body) => {
    await show({ [read]: body() });
    expect(screen.getByRole('alert')).toHaveTextContent('these figures are incomplete');
  });

  it('shows a cut-short count as a minimum', async () => {
    await show({
      throughput: throughput({ truncated: true }),
      economics: economics({ truncated: true }),
    });
    expect(valueOf('Changes shipped')).toBe('At least 1');
    expect(valueOf('Spent')).toBe('At least $4.00');
  });

  it.each([
    [45, 'warn', 'Close to the budget: $45.00 of $50.00'],
    [51, 'over', 'Over budget: $51.00 of $50.00'],
  ] as const)('raises a budget that has spent $%d', async (spent_usd, tier, message) => {
    const [budget] = golden<RepoEconomics>('economics').budgets!;
    await show({ economics: economics({ budgets: [{ ...budget, spent_usd, tier }] }) });
    expect(screen.getByRole('alert')).toHaveTextContent(message);
  });
});

describe('rules', () => {
  async function show(body: unknown) {
    stub({ posture: body });
    open();
    await settled();
  }

  it('describes each step in words, with its source', async () => {
    await show(posture());
    expect(screen.getByRole('link', { name: 'the newest work' })).toHaveAttribute(
      'href',
      '/runs/00000000-0000-0000-0000-000000000001',
    );
    const rules = within(
      screen.getByText('Rules for feature change').closest('details') as HTMLElement,
    );
    expect(rules.getByText('Plan').nextSibling).toHaveTextContent(
      'Done by claude-code. Reviewed by one agent (claude-opus-5-5). Needs approval from any of tech_lead.',
    );
    expect(rules.getByText('Build').nextSibling).toHaveTextContent(
      "Meant to use at most 1,000 tokens. Fishhawk doesn't enforce this.",
    );
    expect(rules.getByText('Budget').nextSibling).toHaveTextContent('$50 a week.');
    expect(screen.queryByText(/doesn't report who may approve/)).toBeNull();
  });

  it('says approvers are not reported for version 2, instead of implying there are none', async () => {
    const rules = posture({ version: '2', schema_major: 2 });
    delete rules.workflows[0].stages[0].gates![0].approvers_any_of;
    await show(rules);
    const gap = screen.getByText(/doesn't report who may approve/);
    expect(gap.closest('details')).toBeNull();
    expect(screen.getByText(/Needs approval\. Fishhawk does not report from whom/)).toBeTruthy();
  });

  it('says so even when version 2 lists no approval step', async () => {
    const rules = posture({ version: '2', schema_major: 2 });
    delete rules.workflows[0].stages[0].gates;
    await show(rules);
    expect(screen.getByText(/doesn't report who may approve/)).toBeInTheDocument();
  });

  it('warns about a version this server does not know, even if marked valid', async () => {
    await show(posture({ version: '9.0', schema_major: 9, schema_supported: false }));
    expect(screen.getByRole('alert')).toHaveTextContent('version 9.0');
    expect(screen.getByRole('alert')).not.toHaveTextContent('has an error');
  });

  it('warns about an error in the rules and shows it as text', async () => {
    await show(posture({ spec_valid: false, spec_error: 'stages[0]: <b>bad</b>', workflows: [] }));
    expect(screen.getByRole('alert')).toHaveTextContent('stages[0]: <b>bad</b>');
    expect(screen.queryByText(/don't describe any kind of work/)).toBeNull();
  });

  it('says when no work has recorded its rules', async () => {
    await show({});
    expect(screen.getByText(/No work here has recorded its rules yet/)).toBeInTheDocument();
    expect(screen.queryByRole('alert')).toBeNull();
  });
});
