import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import type {
  AutonomyTier,
  DelegationConfirmationResponse,
  DelegationWorkflowStatus,
  RepoDelegation,
} from '@/api/captain';
import { LimitsRoute } from './limits';

/*
 * The real page over the real client and a stubbed fetch. The two kinds of
 * work have different hashes from each other and from the whole view, so
 * confirming with the wrong one fails.
 */
const VIEW = 'v'.repeat(64);
const FEATURE = 'a'.repeat(64);
const BUG = 'b'.repeat(64);
const LIST = '/repos/acme/app/limits';
const ONE = `${LIST}?workflow=bug_fix`;

const view = (over: Partial<RepoDelegation> = {}): RepoDelegation => ({
  repo: 'acme/app',
  source: 'ref',
  schema_major: 2,
  content_hash: VIEW,
  workflows: [
    {
      id: 'feature_change',
      autonomy: 'medium',
      matrix: [
        { action: 'approve', mode: 'auto', condition: 'clean_dual_approval', source: 'tier' },
        { action: 'merge', mode: 'gated', source: 'tier' },
      ],
      must_page_human: ['plan_rejection'],
      model_policy: {
        strategy: 'explicit_defaults',
        defaults: { plan: 'opus' },
        allowed: ['opus'],
      },
      escalations: [
        {
          match: { paths: ['db/migrations/**'], labels: ['risky'] },
          max_autonomy: 'low',
          approvals: { count: 2, member_of: 'acme/dba', min_permission: 'maintain' },
          ceiling_matrix: [
            { action: 'approve', mode: 'gated', source: 'escalation' },
            { action: 'merge', mode: 'gated', source: 'tier' },
          ],
        },
      ],
      content_hash: FEATURE,
    },
    { id: 'bug_fix', autonomy: 'high', matrix: [], content_hash: BUG },
  ],
  confirmation: {
    captain: 'github:octo',
    seat_sequence: 7,
    unconfirmed_workflows: ['bug_fix'],
  },
  ...over,
});
const verdicts = (
  workflows: DelegationWorkflowStatus[] = [
    {
      workflow: 'feature_change',
      status: 'confirmed',
      confirmation: {
        subject: 'github:octo',
        content_hash: FEATURE,
        sequence: 8,
        entry_hash: 'e',
        at: '2026-09-28T12:00:00Z',
      },
    },
    { workflow: 'bug_fix', status: 'unconfirmed', reason: 'handover' },
  ],
  captain: string | null = 'github:octo',
): DelegationConfirmationResponse => ({
  repo: 'acme/app',
  source: 'ref',
  captain,
  seat_sequence: 7,
  workflows,
  unconfirmed_workflows: [],
  skipped_entries: 0,
  ignored_entries: 0,
});
const withLevel = (autonomy?: AutonomyTier) =>
  view({ workflows: [{ id: 'bug_fix', autonomy, matrix: [], content_hash: BUG }] });

interface Reply {
  status?: number;
  body: unknown;
}
const refusal = (status: number, error: string, details?: object): Reply => ({
  status,
  body: { error, message: 'server says no', details },
});

function stub({
  limits = { body: view() },
  confirmations = { body: verdicts() },
  answer = { body: { repo: 'acme/app', workflow: {}, event: {} } },
}: {
  limits?: Reply | ((read: number) => Reply);
  confirmations?: Reply;
  answer?: Reply | Promise<Reply>;
} = {}) {
  let reads = 0;
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    let reply: Reply;
    if (init?.method === 'POST') reply = await answer;
    else if (String(input).endsWith('/confirmation')) reply = confirmations;
    else reply = typeof limits === 'function' ? limits(++reads) : limits;
    return Response.json(reply.body, { status: reply.status ?? 200 });
  });
  vi.stubGlobal('fetch', fetchMock);
  return {
    urls: () => fetchMock.mock.calls.map(([url]) => String(url)),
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

async function open(path: string) {
  render(
    <MemoryRouter initialEntries={[path]}>
      <Routes>
        <Route path="/repos/:owner/:name/limits" element={<LimitsRoute />} />
      </Routes>
    </MemoryRouter>,
  );
  await settled();
}
const settled = () => waitFor(() => expect(screen.queryByText(/^(Loading|Checking)/)).toBeNull());

const row = (name: string) => screen.getByRole('link', { name: new RegExp(`^${name}`, 'i') });
const button = (name: string) => screen.queryByRole('button', { name });
const press = (name: string) => fireEvent.click(screen.getByRole('button', { name }));
const fill = (label: string, value: string) =>
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
const levels = (label: string) =>
  [...(screen.getByLabelText(label) as HTMLSelectElement).options]
    .map((o) => o.value)
    .filter(Boolean);
const valueOf = (label: string, index = 0) =>
  screen.getAllByText(label, { selector: 'dt' })[index].parentElement!.querySelector('dd')!;

const CONFIRM = 'Confirm these limits';
const ASK = 'Ask for stricter limits';

beforeEach(() => {
  vi.spyOn(document, 'cookie', 'get').mockReturnValue('__Host-csrf=token-1');
});
afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe('the list', () => {
  it('shows each kind of work, what agents may do and whether it is confirmed', async () => {
    const s = stub();
    await open(LIST);
    expect(row('feature change')).toHaveTextContent('Agents may, on conditions: approve work');
    expect(row('feature change')).toHaveTextContent('Confirmed');
    expect(row('bug fix')).toHaveTextContent('A person decides everything');
    expect(row('bug fix')).toHaveTextContent('Not confirmed');
    expect(row('bug fix')).toHaveTextContent(/^Bug fix/);
    expect(row('bug fix')).toHaveAttribute('href', ONE);
    expect(s.urls().sort()).toEqual([
      '/v0/repos/acme/app/delegation',
      '/v0/repos/acme/app/delegation/confirmation',
    ]);
  });

  it('gives the server message when the limits cannot be read', async () => {
    stub({ limits: refusal(503, 'github_unconfigured') });
    await open(LIST);
    expect(screen.getByRole('alert')).toHaveTextContent('nothing can be confirmed or lowered');
    expect(screen.getByRole('alert')).toHaveTextContent('server says no');
  });
});

/*
 * The confirmation read succeeds in the first two, so only the check on the
 * limits themselves keeps "Confirmed" off the page.
 */
describe('an unread confirmation is never shown as confirmed', () => {
  it.each([
    ['is missing', { limits: { body: view({ confirmation: undefined }) } }, 'left it out'],
    [
      'could not be read',
      {
        limits: {
          body: view({
            confirmation: {
              captain: null,
              seat_sequence: 0,
              unconfirmed_workflows: [],
              unavailable: 'chain_read_failed',
            },
          }),
        },
      },
      'chain_read_failed',
    ],
    ['failed', { confirmations: refusal(500, 'internal') }, 'server says no'],
  ])('when it %s', async (_, replies, why) => {
    stub(replies);
    await open(LIST);
    expect(screen.getByRole('alert')).toHaveTextContent("can't say which limits");
    expect(screen.getByRole('alert')).toHaveTextContent(why);
    for (const name of ['feature change', 'bug fix']) {
      expect(row(name)).toHaveTextContent('Unknown');
      expect(row(name)).not.toHaveTextContent(/confirmed/i);
    }
  });

  it('when the server leaves one kind of work out', async () => {
    stub({
      confirmations: { body: verdicts([{ workflow: 'feature_change', status: 'confirmed' }]) },
    });
    await open(LIST);
    expect(row('feature change')).toHaveTextContent('Confirmed');
    expect(row('bug fix')).toHaveTextContent('Unknown');
  });

  it('when the server keeps none, which also turns both answers off', async () => {
    const replies = {
      limits: { body: view({ confirmation: undefined }) },
      confirmations: refusal(501, 'delegation_confirm_unconfigured'),
    };
    stub(replies);
    await open(ONE);
    expect(screen.getByRole('alert')).toHaveTextContent(
      "doesn't keep confirmations, so limits can't be confirmed or lowered here",
    );
    expect(button(CONFIRM)).toBeNull();
    expect(button(ASK)).toBeNull();
  });
});

describe('one kind of work', () => {
  it.each([
    [{ status: 'unconfirmed', reason: 'handover' }, 'since the captain last changed'],
    [{ status: 'unconfirmed', reason: 'hash_stale' }, 'changed after they were confirmed'],
    [{ status: 'unconfirmed' }, 'The captain has not confirmed'],
    [{ status: 'no_captain' }, 'never been a captain'],
    [{ status: 'confirmed' }, 'The captain confirmed these limits.'],
  ] as const)('%o has its own sentence', async (status, sentence) => {
    stub({ confirmations: { body: verdicts([{ workflow: 'bug_fix', ...status }]) } });
    await open(ONE);
    expect(screen.getByText(new RegExp(sentence))).toBeInTheDocument();
  });

  it('shows everything a confirmation covers', async () => {
    stub();
    await open(`${LIST}?workflow=feature_change`);
    expect(screen.getByText('octo confirmed these limits.')).toBeInTheDocument();
    expect(valueOf('Overall level')).toHaveTextContent('Medium');
    expect(valueOf('Approve work')).toHaveTextContent('Yes, when every reviewer approves');
    expect(valueOf('Merge')).toHaveTextContent('No. A person decides.');
    expect(valueOf('Waive a concern')).toHaveTextContent('Unknown');
    expect(valueOf('Always calls a person for')).toHaveTextContent('a rejected plan');
    expect(valueOf('Files')).toHaveTextContent('db/migrations/**');
    expect(valueOf('Labels')).toHaveTextContent('risky');
    expect(valueOf('Highest level')).toHaveTextContent('Low');
    expect(valueOf('A person decides').textContent).toBe('Approve work');
    expect(valueOf('Approvals needed')).toHaveTextContent(
      'At least two, from acme/dba, with at least maintain access',
    );
    expect(valueOf('Default for plan')).toHaveTextContent('opus');
    expect(valueOf('Allowed')).toHaveTextContent('opus');
    expect(screen.getByText(/A single step can set its own limits/)).toBeInTheDocument();
    // Nothing is waiting to be confirmed.
    expect(button(CONFIRM)).toBeNull();
    expect(button(ASK)).toBeEnabled();
  });

  it('confirms with its own hash, then says so', async () => {
    const s = stub();
    await open(ONE);
    press(CONFIRM);
    expect(await screen.findByText('Confirmed the agent limits for bug fix.')).toBeInTheDocument();
    expect(s.posts()).toEqual([
      {
        path: '/v0/repos/acme/app/delegation/confirm',
        csrf: 'token-1',
        body: { workflow: 'bug_fix', content_hash: BUG },
      },
    ]);
    // The list reads the confirmations again instead of assuming.
    await waitFor(() =>
      expect(s.urls().filter((u) => u.endsWith('/confirmation'))).toHaveLength(2),
    );
  });

  it('sends one confirmation, and claims nothing until the server accepts it', async () => {
    let accept!: (reply: Reply) => void;
    const s = stub({ answer: new Promise<Reply>((done) => (accept = done)) });
    await open(ONE);
    press(CONFIRM);
    press(CONFIRM);
    expect(s.posts()).toHaveLength(1);
    expect(button(ASK)).toBeDisabled();
    expect(screen.queryByText(/^Confirmed the agent/)).toBeNull();
    accept({ body: {} });
    expect(await screen.findByText(/^Confirmed the agent/)).toBeInTheDocument();
  });

  it('reads the limits again when they changed, and confirms only the new ones', async () => {
    const changed = 'c'.repeat(64);
    const s = stub({
      limits: (read) => ({
        body:
          read === 1
            ? view()
            : view({
                workflows: [{ id: 'bug_fix', autonomy: 'low', matrix: [], content_hash: changed }],
              }),
      }),
      answer: refusal(409, 'delegation_hash_stale', { current_content_hash: changed }),
    });
    await open(ONE);
    expect(valueOf('Overall level')).toHaveTextContent('High');
    press(CONFIRM);
    await waitFor(() => expect(valueOf('Overall level')).toHaveTextContent('Low'));
    await settled();
    expect(screen.getByRole('alert')).toHaveTextContent('These limits changed after you opened');
    press(CONFIRM);
    await waitFor(() => expect(s.posts()).toHaveLength(2));
    expect(s.posts()[1].body).toEqual({ workflow: 'bug_fix', content_hash: changed });
  });

  it.each([
    [403, 'delegation_not_captain', 'the server says that is not you', true],
    [403, 'delegation_agent_identity_refused', 'Only a person can do this', true],
    [418, 'brand_new_refusal', 'server says no', true],
    [409, 'delegation_no_captain', 'Nobody is captain', false],
    [422, 'workflow_spec_invalid', 'The rules file has an error', false],
    [501, 'delegation_confirm_unconfigured', "doesn't keep confirmations", false],
  ])('%i %s is explained (can try again: %#)', async (status, code, sentence, again) => {
    stub({ answer: refusal(status, code) });
    await open(ONE);
    press(CONFIRM);
    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent(sentence);
    expect(alert).toHaveTextContent('Your answer was not recorded.');
    expect(alert).toHaveTextContent(code);
    expect(button(CONFIRM) !== null).toBe(again);
  });

  it('offers no answer when nobody is captain', async () => {
    stub({
      confirmations: { body: verdicts([{ workflow: 'bug_fix', status: 'no_captain' }], null) },
    });
    await open(ONE);
    expect(screen.getByRole('link', { name: 'Take command' })).toHaveAttribute(
      'href',
      '/repos/acme/app/command',
    );
    expect(button(CONFIRM)).toBeNull();
    expect(button(ASK)).toBeNull();
  });

  it('shows an earlier request as text', async () => {
    stub({
      confirmations: {
        body: verdicts([
          {
            workflow: 'bug_fix',
            status: 'unconfirmed',
            lower_proposal: {
              subject: 'github:octo',
              reason: '<i>too loose</i>',
              filed_ref: 'https://example.com/9',
              sequence: 9,
              entry_hash: 'e',
              at: '2026-09-28T12:00:00Z',
            },
          },
        ]),
      },
    });
    await open(ONE);
    expect(valueOf('Already asked for')).toHaveTextContent(
      'octo asked for stricter limits: <i>too loose</i>',
    );
  });

  it('says when the rules have no such kind of work', async () => {
    stub();
    await open(`${LIST}?workflow=gone`);
    expect(screen.getByRole('heading', { name: 'No limits for gone' })).toBeInTheDocument();
    expect(screen.queryAllByRole('button')).toHaveLength(0);
  });
});

describe('asking for stricter limits', () => {
  const LEVEL = 'Overall level';
  const FILES = 'Files that need a lower level (optional)';
  const FILE_LEVEL = 'Highest level for those files';
  const REASON = 'Why should it be stricter?';
  const filed = {
    number: 31,
    url: 'https://github.com/acme/app/issues/31',
    title: 'Lower <b>bug_fix</b>',
  };

  async function form(replies: Parameters<typeof stub>[0] = {}) {
    const s = stub(replies);
    await open(ONE);
    press(ASK);
    return s;
  }

  it('offers only lower levels', async () => {
    await form();
    expect(levels(LEVEL)).toEqual(['medium', 'low']);
    expect(levels(FILE_LEVEL)).toEqual(['medium', 'low']);
    fill(LEVEL, 'low');
    expect(levels(FILE_LEVEL)).toEqual(['low']);
  });

  it('drops a file level that is no longer low enough', async () => {
    await form();
    fill(FILES, 'db/**');
    fill(FILE_LEVEL, 'medium');
    fill(REASON, 'why');
    expect(button(ASK)).toBeEnabled();
    fill(LEVEL, 'low');
    expect(screen.getByLabelText(FILE_LEVEL)).toHaveValue('');
    expect(button(ASK)).toBeDisabled();
  });

  it.each([
    ['low', /already have the lowest level/],
    [undefined, /set no overall level/],
  ] as const)('offers nothing from level %s', async (level, sentence) => {
    await form({ limits: { body: withLevel(level) } });
    expect(screen.getByText(sentence)).toBeInTheDocument();
    expect(button(ASK)).toBeNull();
    expect(screen.queryByRole('combobox')).toBeNull();
  });

  it('needs a change and a reason, and says which is missing', async () => {
    await form();
    expect(button(ASK)).toBeDisabled();
    expect(screen.getByText(/Choose a lower level, or name files/)).toBeInTheDocument();
    fill(LEVEL, 'medium');
    expect(screen.getByText('Say why first.')).toBeInTheDocument();
    fill(REASON, '   ');
    expect(button(ASK)).toBeDisabled();
    fill(REASON, 'too loose');
    expect(button(ASK)).toBeEnabled();
    fill(FILES, 'db/**');
    expect(button(ASK)).toBeDisabled();
    expect(screen.getByText(/give both the files and their level/)).toBeInTheDocument();
    fill(FILES, '');
    fill(LEVEL, '');
    expect(button(ASK)).toBeDisabled();
  });

  it('sends exactly what was filled in, and does not say the limits changed', async () => {
    const s = await form({
      answer: { body: { repo: 'acme/app', workflow: {}, event: {}, filed } },
    });
    fill(LEVEL, 'medium');
    fill(FILES, 'db/migrations/**\n deploy/** ,');
    fill(FILE_LEVEL, 'low');
    fill(REASON, ' too loose ');
    fill('Parent epic', ' #9 ');
    fill('Labels', 'area:backend, phase:beta');
    fill('Title values', 'area=backend, junk');
    press(ASK);
    const notice = await screen.findByText(/Filed issue/);
    expect(s.posts()).toEqual([
      {
        path: '/v0/repos/acme/app/delegation/lower',
        csrf: 'token-1',
        body: {
          workflow: 'bug_fix',
          reason: 'too loose',
          proposed_tier: 'medium',
          proposed_escalation: { paths: ['db/migrations/**', 'deploy/**'], max_autonomy: 'low' },
          parent_epic: '#9',
          labels: ['area:backend', 'phase:beta'],
          title_vars: { area: 'backend' },
        },
      },
    ]);
    expect(notice).toHaveTextContent('Lower <b>bug_fix</b>');
    expect(within(notice).getByRole('link', { name: '#31' })).toHaveAttribute('href', filed.url);
    expect(screen.getByText(/The limits haven't changed/)).toBeInTheDocument();
  });

  it('can ask for a file limit alone, and leaves out what is empty', async () => {
    const s = await form();
    fill(FILES, 'db/**');
    fill(FILE_LEVEL, 'medium');
    fill(REASON, 'why');
    press(ASK);
    expect(await screen.findByText(/didn't say which issue/)).toBeInTheDocument();
    expect(s.posts()[0].body).toEqual({
      workflow: 'bug_fix',
      reason: 'why',
      proposed_escalation: { paths: ['db/**'], max_autonomy: 'medium' },
    });
  });

  it.each([
    [400, 'delegation_raise_refused', 'This would not lower the limits.'],
    [400, 'delegation_nothing_proposed', 'This would change nothing.'],
    [422, 'work_item_invalid', "doesn't fit this repository's rules for issues"],
    [418, 'brand_new_refusal', 'server says no'],
  ])('keeps the form after %i %s', async (status, code, sentence) => {
    const s = await form({ answer: refusal(status, code) });
    fill(LEVEL, 'low');
    fill(REASON, 'why');
    press(ASK);
    expect(await screen.findByRole('alert')).toHaveTextContent(sentence);
    expect(s.posts()).toHaveLength(1);
    expect(screen.getByLabelText(REASON)).toHaveValue('why');
    expect(screen.queryByText(/Filed issue/)).toBeNull();
  });

  it('does not invite a second issue when the first may have been filed', async () => {
    await form({ answer: refusal(502, 'work_item_filing_failed') });
    fill(LEVEL, 'low');
    fill(REASON, 'why');
    press(ASK);
    expect(await screen.findByRole('alert')).toHaveTextContent('Look for it on GitHub');
    expect(button(ASK)).toBeNull();
  });

  it('does not invite a second issue when one was filed but not recorded', async () => {
    await form({ answer: refusal(500, 'internal', { filed_ref: 'acme/app#4243' }) });
    fill(LEVEL, 'low');
    fill(REASON, 'why');
    press(ASK);
    expect(await screen.findByRole('alert')).toHaveTextContent(
      "An issue was filed (acme/app#4243), but Fishhawk couldn't record your answer",
    );
    expect(button(ASK)).toBeNull();
  });
});
