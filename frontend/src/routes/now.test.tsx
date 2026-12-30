import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { AttentionItem, AttentionList, WorkItem, WorkList } from '@/api/types';
import { DECISION_VERBS, isDrivePlaneVerb } from '@/attention/decision-verbs';
import { countWordCap } from '@/lib/words';
import { decisionPath } from '@/decisions/decision-path';
import { MAX_REQUEST_PAGES } from '@/now/needs';
import { movingTitle } from '@/now/work-state';
import { Now } from './now';

const golden = JSON.parse(
  readFileSync(resolve(__dirname, '../../../testdata/wire/attention_list.json'), 'utf8'),
) as AttentionList;

const mixed = JSON.parse(
  readFileSync(resolve(__dirname, '../../../testdata/wire/attention_list_mixed.json'), 'utf8'),
) as AttentionList;

const captainPage = JSON.parse(
  readFileSync(resolve(__dirname, '../../../testdata/wire/captain_request_list.json'), 'utf8'),
);

const decisions = (items: AttentionItem[] = [], over = {}): AttentionList => ({
  items,
  degraded: [],
  truncated: false,
  scanned_runs: 0,
  ...over,
});
const piece = (over: Partial<WorkItem> = {}): WorkItem => ({
  run_id: 'r1',
  repo: 'acme/app',
  title: 'Faster search',
  step: 'build',
  steps_done: 1,
  steps_total: 4,
  state: 'moving',
  started_at: '2026-12-26T10:00:00Z',
  ...over,
});
const work = (items: WorkItem[] = [], over: Partial<WorkList> = {}): WorkList => ({
  items,
  shipped: [],
  truncated: false,
  degraded: [],
  checked_at: '2026-12-26T12:00:00Z',
  ...over,
});
const copies = (n: number) =>
  Array.from({ length: n }, (_, i) => ({
    ...golden.items[0],
    id: `d${i}`,
    run_id: `run${i}`,
    title: `Item ${i}`,
  }));

/** What agents ask the captain. Set it before opening the page. */
let requests: unknown;
let answers: { attention: unknown; work: unknown };

async function open(attention: unknown, workList: unknown = work(), state?: unknown) {
  answers = { attention, work: workList };
  render(
    <MemoryRouter initialEntries={[{ pathname: '/', state }]}>
      <Now />
    </MemoryRouter>,
  );
  await act(() => vi.advanceTimersByTimeAsync(0));
}
const nextCheck = () => act(() => vi.advanceTimersByTimeAsync(30_000));
const title = () => screen.getByRole('heading', { level: 1 }).textContent;

beforeEach(() => {
  requests = undefined;
  vi.useFakeTimers();
  vi.setSystemTime(new Date('2026-12-26T12:00:00Z'));
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string) => {
      const answer = url.startsWith('/v0/work')
        ? answers.work
        : url.startsWith('/v0/captain-requests')
          ? typeof requests === 'function'
            ? await requests(new URL(url, location.href).searchParams.get('cursor'))
            : (requests ?? { items: [] })
          : await answers.attention;
      if (answer instanceof Response) return answer.clone();
      if (answer === 'hangs') return new Promise<Response>(() => {});
      if (answer === 'down') throw new TypeError('Failed to fetch');
      return new Response(JSON.stringify(answer), { status: 200 });
    }),
  );
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('what needs you', () => {
  it('lists parked decisions in server order, linked to their screens', async () => {
    await open(golden);
    const count = golden.items.length;
    expect(title()).toBe(`${countWordCap(count)} things need you`);
    const more = screen.queryByRole('button', { name: /^Show \d+ more$/ });
    if (more) fireEvent.click(more);
    const links = within(screen.getByRole('list', { name: 'Needs you' })).getAllByRole('link');
    expect(links.map((l) => l.getAttribute('href'))).toEqual(
      golden.items.map((i) =>
        DECISION_VERBS[i.kind].length || i.kind === 'acceptance_disposition'
          ? decisionPath(i.id)
          : i.detail_path,
      ),
    );
    expect(document.title).toBe(`(${count}) Fishhawk`);
    for (const el of [...screen.queryAllByRole('button'), ...screen.getAllByRole('link')]) {
      expect(isDrivePlaneVerb(el.textContent ?? ''), `"${el.textContent}"`).toBe(false);
    }
  });

  it('asks for the longest list the server allows', async () => {
    await open(golden);
    expect(vi.mocked(fetch).mock.calls.map(([u]) => u)).toContain('/v0/attention?limit=500');
  });

  it('shows seven and gives the exact number remaining', async () => {
    await open(decisions(copies(10)));
    const list = screen.getByRole('list', { name: 'Needs you' });
    expect(within(list).getAllByRole('link')).toHaveLength(7);
    fireEvent.click(screen.getByRole('button', { name: 'Show 3 more' }));
    expect(within(list).getAllByRole('link')).toHaveLength(10);
  });

  it('shows the decisions when the requests never arrive, and gives no all-clear', async () => {
    requests = 'hangs';
    await open(decisions(copies(1)));
    await act(() => vi.advanceTimersByTimeAsync(8_000));
    expect(
      within(screen.getByRole('list', { name: 'Needs you' })).getAllByRole('link'),
    ).toHaveLength(1);
    answers.attention = decisions([]);
    await nextCheck();
    await act(() => vi.advanceTimersByTimeAsync(8_000));
    expect(screen.queryByText(/Nothing needs you/)).toBeNull();
  });

  it('leaves out a waiting time the server did not give', async () => {
    await open(decisions([{ ...copies(1)[0], since: undefined }]));
    expect(screen.getByRole('list', { name: 'Needs you' })).not.toHaveTextContent(/min|h$|days/);
  });

  it('confirms the last answer, even when the list is down', async () => {
    await open('down', work(), { decided: 'Approved the plan.' });
    expect(screen.getByText('Approved the plan.')).toBeInTheDocument();
  });
});

describe('never a false all-clear', () => {
  it('says nothing needs you only after a complete check', async () => {
    await open(decisions());
    expect(title()).toBe('Nothing needs you');
  });

  it.each([
    ['truncated', { truncated: true }],
    ['degraded', { degraded: [{ reason: 'stage_read_failed' }] }],
  ])('not when the list is %s', async (_, over) => {
    await open(decisions([], over));
    expect(title()).toBe("Couldn't check everything");
    expect(screen.queryByText('Nothing needs you')).not.toBeInTheDocument();
    expect(screen.getByRole('alert')).toHaveTextContent('may be missing');
    expect(
      within(screen.getByRole('alert')).getByRole('link', { name: 'See all work' }),
    ).toHaveAttribute('href', '/runs');
    expect(screen.getByText(/Total unknown/)).toBeInTheDocument();
  });

  it('counts from below when an incomplete list has decisions', async () => {
    await open(decisions(copies(2), { truncated: true }));
    expect(title()).toBe('At least two things need you');
  });

  it('not before the first answer, nor when it fails', async () => {
    await open('down');
    expect(title()).toBe("Couldn't check what needs you");
  });

  it('not when work waits for a person without a decision here', async () => {
    await open(decisions(), work([piece({ state: 'needs_person' })]));
    expect(title()).toBe('No decision is waiting for you');
    expect(screen.getByText('No moving, one waiting for a person')).toBeInTheDocument();
  });

  it('labels old data and pauses decisions while offline', async () => {
    await open(decisions(copies(2)));
    answers.attention = 'down';
    await nextCheck();
    expect(title()).toMatch(/^Two things needed you at /);
    expect(screen.getByRole('alert')).toHaveTextContent("Fishhawk can't be reached");
    const list = screen.getByRole('list', { name: 'Needs you' });
    expect(within(list).queryByRole('link')).not.toBeInTheDocument();
    answers.attention = decisions(copies(2));
    await nextCheck();
    expect(title()).toBe('Two things need you');
  });
});

describe('requests to the captain', () => {
  const ask = {
    reference: 'acme/app D7',
    repository: 'acme/app',
    id: 'D7',
    kind: 'decision',
    state: 'open',
    question: 'Keep the old export page?',
    raised_at: '2026-12-26T10:00:00Z',
  };

  const reference = captainPage.items[1];
  const future = { ...ask, kind: 'future' };
  const skipped = "Some entries for the captain can't be shown here yet";
  const failed = "Part of the list didn't load";
  const links = () => within(screen.getByRole('list', { name: 'Needs you' })).getAllByRole('link');

  it('renders only known entries on a mixed captain page', async () => {
    requests = { ...captainPage, items: [...captainPage.items, future] };
    await open(decisions());
    expect(title()).toBe('At least two things need you');
    expect(document.title).toBe('(2+) Fishhawk');
    expect(links()).toHaveLength(1);
    expect(links()[0]).toHaveTextContent('Release the migration?');
    expect(links()[0]).toHaveAttribute('href', '/requests/acme/app/D7');
    expect(screen.getByRole('alert')).toHaveTextContent(skipped);
  });

  it('renders a known action and treats the fixed notice alone as complete', async () => {
    requests = {
      ...captainPage,
      items: [
        { ...ask, kind: 'action', id: 'A2', reference: 'acme/app A2', step: 'Run the export' },
      ],
    };
    await open(decisions());
    expect(title()).toBe('One thing needs you');
    expect(links()[0]).toHaveTextContent('Run the export');
    expect(links()[0]).toHaveAttribute('href', '/requests/acme/app/A2');
  });

  it.each([
    ['reference with prose', { ...reference, summary: 'hidden' }],
    ['unknown kind', future],
    ['missing kind', { ...ask, kind: undefined }],
    ['conflicting sequence', { ...ask, sent_sequence: 42 }],
    ['conflicting envelope', { ...ask, request: null }],
    ['missing id', { ...ask, id: undefined }],
    ['blank repository', { ...ask, repository: ' ' }],
    ['invalid reference', { ...ask, reference: 2 }],
    ['null', null],
    ['primitive', 'future'],
  ])('skips %s without claiming a read failed', async (_, item) => {
    requests = { items: [item] };
    await open(decisions());
    expect(title()).toBe("Couldn't check everything");
    expect(screen.getByRole('alert')).toHaveTextContent(skipped);
    expect(screen.getByRole('alert')).not.toHaveTextContent(failed);
    expect(screen.queryByRole('list', { name: 'Needs you' })).toBeNull();
    expect(screen.queryByText('Nothing needs you')).toBeNull();
    expect(screen.getByText(/Total unknown/)).toBeInTheDocument();
  });

  it('follows the opaque cursor past a page with no requests and checks each page', async () => {
    const pages = vi.fn((cursor) =>
      cursor === null ? { items: [reference], next_cursor: 'offset+/=' } : { items: [future, ask] },
    );
    requests = pages;
    await open(decisions());
    expect(pages.mock.calls).toEqual([[null], ['offset+/=']]);
    expect(links()).toHaveLength(1);
    expect(links()[0]).toHaveAttribute('href', '/requests/acme/app/D7');
    expect(title()).toBe('At least two things need you');
    expect(screen.getByRole('alert')).toHaveTextContent(skipped);
  });

  it('keeps requests in page order and finishes on the last allowed page', async () => {
    requests = (cursor: string | null) => {
      const page = Number(cursor) + 1;
      if (page === 20) return { items: [{ ...ask, id: 'D1', reference: 'acme/app D1' }] };
      return { items: page === 1 ? [ask] : [], next_cursor: String(page) };
    };
    await open(decisions());
    expect(inboxCalls()).toHaveLength(20);
    expect(title()).toBe('Two things need you');
    expect(links().map((link) => link.getAttribute('href'))).toEqual([
      '/requests/acme/app/D7',
      '/requests/acme/app/D1',
    ]);
  });

  it('keeps the first row and later new requests when pages overlap', async () => {
    const pages = vi.fn((cursor) =>
      cursor
        ? {
            items: [
              { ...ask, question: 'Updated question?' },
              { ...ask, id: 'D1', reference: 'acme/app D1' },
            ],
          }
        : { items: [ask], next_cursor: 'more' },
    );
    requests = pages;
    await open(decisions());
    expect(pages.mock.calls).toEqual([[null], ['more']]);
    expect(links().map((link) => link.getAttribute('href'))).toEqual([
      '/requests/acme/app/D7',
      '/requests/acme/app/D1',
    ]);
    expect(links()[0]).toHaveTextContent(ask.question);
    expect(title()).toBe('At least two things need you');
    expect(screen.getByRole('alert')).toHaveTextContent(failed);
  });

  it('reports an incomplete read when the last page only repeats a request', async () => {
    requests = (cursor: string | null) =>
      cursor ? { items: [ask] } : { items: [reference, ask], next_cursor: 'more' };
    await open(decisions());
    expect(links()).toHaveLength(1);
    expect(title()).toBe('At least two things need you');
    expect(screen.getByRole('alert')).toHaveTextContent(failed);
  });

  it('stops at the page maximum and reports the incomplete list', async () => {
    const pages = vi.fn((cursor) =>
      Number(cursor) < MAX_REQUEST_PAGES
        ? { items: [], next_cursor: String(Number(cursor) + 1) }
        : { items: [ask] },
    );
    requests = pages;
    await open(decisions());
    expect(pages).toHaveBeenCalledTimes(20);
    expect(title()).toBe("Couldn't check everything");
    expect(screen.getByRole('alert')).toHaveTextContent(failed);
    expect(screen.queryByRole('list', { name: 'Needs you' })).toBeNull();
  });

  it.each([
    'down',
    new Response(JSON.stringify({ error: { code: 'captain_requests_unconfigured' } }), {
      status: 503,
    }),
  ])('keeps earlier requests when a later page fails (%s)', async (failure) => {
    requests = (cursor: string | null) =>
      cursor ? failure : { items: [ask, future], next_cursor: 'more' };
    await open(decisions());
    expect(title()).toBe('At least one thing needs you');
    expect(links()[0]).toHaveAttribute('href', '/requests/acme/app/D7');
    expect(screen.getByRole('alert')).toHaveTextContent(failed);
    expect(screen.getByRole('alert')).not.toHaveTextContent(skipped);
  });

  it('uses one timeout for all pages and cancels the outstanding read', async () => {
    requests = async (cursor: string | null) => {
      if (cursor) return 'hangs';
      await new Promise((resolve) => setTimeout(resolve, 6000));
      return { items: [ask], next_cursor: 'more' };
    };
    await open(decisions());
    await act(() => vi.advanceTimersByTimeAsync(8000));
    const second = vi.mocked(fetch).mock.calls.find(([url]) => String(url).includes('cursor=more'));
    expect(second?.[1]?.signal?.aborted).toBe(true);
    expect(title()).toBe('At least one thing needs you');
    expect(links()[0]).toHaveAttribute('href', '/requests/acme/app/D7');
    expect(screen.getByRole('alert')).toHaveTextContent(failed);
  });

  it('reports an incomplete queue even with a skipped reference', async () => {
    requests = { items: [{ ...reference, summary: 'hidden' }] };
    await open(decisions([], { truncated: true }));
    expect(screen.getByRole('alert')).toHaveTextContent(failed);
  });

  it('keeps an early truncation flag through the last page', async () => {
    requests = (cursor: string | null) =>
      cursor ? { items: [ask] } : { items: [], next_cursor: 'more', escalations_truncated: true };
    await open(decisions());
    expect(title()).toBe('At least one thing needs you');
    expectGap();
  });

  it('come after the decisions, and count', async () => {
    requests = { items: [ask] };
    await open(decisions(copies(1)));
    expect(title()).toBe('Two things need you');
    const links = within(screen.getByRole('list', { name: 'Needs you' })).getAllByRole('link');
    expect(links[1]).toHaveTextContent('Keep the old export page?');
    expect(links[1]).toHaveAttribute('href', '/requests/acme/app/D7');
    // They aren't work, so the total doesn't include them.
    expect(screen.getByText(/^1 piece of work in all/)).toBeInTheDocument();
  });

  it.each([
    ['a failed read', new Response('{}', { status: 500 })],
    ['a list cut short', { items: [], next_cursor: 'x' }],
    ['truncated references', { items: [], escalations_truncated: true }],
    ['truncated and skipped entries', { items: [future], escalations_truncated: true }],
  ])('never read as "nothing" after %s', async (_, reply) => {
    requests = reply;
    await open(decisions());
    expect(title()).toBe("Couldn't check everything");
    expect(screen.getByRole('alert')).toHaveTextContent(failed);
  });

  it('are not missing from a server that has none', async () => {
    requests = new Response(
      JSON.stringify({ error: { code: 'captain_requests_unconfigured', message: '' } }),
      { status: 503 },
    );
    await open(decisions());
    expect(title()).toBe('Nothing needs you');
  });
});

describe('while someone is reading', () => {
  it('holds new decisions until asked', async () => {
    await open(decisions(copies(1)));
    answers.attention = decisions(copies(3));
    await nextCheck();
    expect(title()).toBe('Three things need you');
    expect(screen.getAllByRole('link', { name: /Let the agent|Approve/ })).toHaveLength(1);
    expect(screen.getByText(/Total unknown/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Show 2 new' }));
    expect(title()).toBe('Three things need you');
  });

  it('shows the first decision at once, because nothing is on screen to keep in place', async () => {
    await open(decisions());
    expect(title()).toBe('Nothing needs you');
    answers.attention = decisions(copies(1));
    await nextCheck();
    expect(title()).toBe('One thing needs you');
    expect(screen.queryByRole('button', { name: /new$/ })).toBeNull();
  });

  it('offers the latest list when a decision has gone', async () => {
    await open(decisions(copies(2)));
    answers.attention = decisions(copies(1));
    await nextCheck();
    fireEvent.click(screen.getByRole('button', { name: 'Show the latest list' }));
    expect(title()).toBe('One thing needs you');
  });

  it("doesn't check while the tab is hidden", async () => {
    await open(decisions());
    const before = vi.mocked(fetch).mock.calls.length;
    vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
    await nextCheck();
    expect(vi.mocked(fetch).mock.calls).toHaveLength(before);
    vi.restoreAllMocks();
  });
});

describe('what is moving', () => {
  it('counts problems apart and adds up to the total', async () => {
    await open(
      decisions([{ ...copies(1)[0], run_id: 'needs' }]),
      work(
        [
          piece({ run_id: 'needs', title: 'Waiting on you', state: 'needs_person' }),
          piece(),
          piece({ run_id: 'r2', state: 'quiet', last_report_at: '2026-12-26T11:20:00Z' }),
          piece({ run_id: 'r3', state: 'failed', step: 'check' }),
        ],
        {
          shipped: [
            { run_id: 's', repo: 'a/b', title: 'Dark theme', merged_at: '2026-12-26T01:00:00Z' },
          ],
        },
      ),
    );
    expect(screen.getByText('One moving, one quiet, one failed')).toBeInTheDocument();
    expect(screen.queryByText('Waiting on you')).not.toBeInTheDocument();
    expect(screen.getByText('Building')).toBeInTheDocument();
    expect(screen.getByText('Quiet for 40 min')).toHaveClass('text-warning');
    expect(screen.getByText('One shipped in the last 24 hours')).toBeInTheDocument();
    expect(screen.getByText('Dark theme')).toBeInTheDocument();
    expect(screen.getByText(/^5 pieces of work in all\. Checked at/)).toBeInTheDocument();
  });

  it('shows an unknown state as unknown, never as healthy', async () => {
    await open(decisions(), work([piece({ state: 'brand_new' as WorkItem['state'] })]));
    expect(screen.getByText('Unknown state')).toHaveClass('text-warning');
    expect(screen.getByText('No moving, one in an unknown state')).toBeInTheDocument();
  });

  it('says so when the work list is missing or incomplete', async () => {
    await open(decisions(), 'down');
    expect(screen.getByText(/can't say what is moving/)).toBeInTheDocument();
  });

  it('gives no total for an incomplete work list', async () => {
    await open(decisions(), work([piece()], { truncated: true }));
    expect(screen.getByText(/work may be missing/)).toBeInTheDocument();
    expect(screen.getByText(/Total unknown/)).toBeInTheDocument();
  });

  it('names an empty list', () => expect(movingTitle([])).toBe('No moving'));
});

/*
 * A field the backend adds or renames must be mirrored in src/api/types.ts, so
 * an unknown key fails here instead of being ignored.
 */
it('mirrors every field of the shared attention fixture', () => {
  const ITEM =
    'id kind priority run_id campaign_id stage_id concern_id amendment_id repo title context detail_path since';
  const CONTEXT =
    'plan_summary review_verdicts questions missing_paths unsatisfied_assertions build_required_paths pull_request_url answered_on reason requested_paths verdict criteria_failed criteria_skipped failed_criteria stage_kind severity category reviewer_model note new_evidence dispute_reasons confirmation_note provenance waive_proposal epic_ref human_led_refs detail';
  expect(Object.keys(golden).sort()).toEqual(['degraded', 'items', 'scanned_runs', 'truncated']);
  for (const item of golden.items) {
    expect(ITEM.split(' ')).toEqual(expect.arrayContaining(Object.keys(item)));
    expect(CONTEXT.split(' ')).toEqual(expect.arrayContaining(Object.keys(item.context)));
  }
});

const inboxCalls = () =>
  vi.mocked(fetch).mock.calls.filter(([url]) => String(url).startsWith('/v0/captain-requests'));
const needsList = () => screen.getByRole('list', { name: 'Needs you' });
const rows = () => within(needsList()).getAllByRole('listitem');
const [askRow, crewRow] = mixed.items.slice(-2);
const ask = askRow.context.captain_request!;
const crew = crewRow.context.crew_escalation!;
const inbox = (items: unknown[], over = {}) => ({
  ...mixed,
  items,
  captain_inbox: { ...mixed.captain_inbox, ...over },
});
const cut = (items: unknown[]) => inbox(items, { page_cut: true });
const unavailable = (items: unknown[]) =>
  decisions([], {
    items,
    captain_inbox: { unavailable: true, page_cut: false, escalations_truncated: false },
  });
const expectGap = () => {
  expect(screen.getByRole('alert')).toHaveTextContent("captain's inbox is incomplete");
  expect(title()).toMatch(/^At least |^Couldn't check everything$/);
  expect(screen.queryByText('Nothing needs you')).toBeNull();
};

describe('mixed attention', () => {
  it('keeps the parked prefix and the ordered session tail from the committed fixture', async () => {
    await open(mixed);
    expect(inboxCalls()).toHaveLength(0);
    expect(title()).toBe('13 things need you');
    expect(document.title).toBe('(13) Fishhawk');
    expect(rows()).toHaveLength(7);
    fireEvent.click(screen.getByRole('button', { name: 'Show 6 more' }));
    expect(rows()).toHaveLength(13);
    expect(mixed.items.slice(0, 11)).toEqual(golden.items);
    expect(
      rows()
        .slice(0, 11)
        .map((row) => within(row).getByRole('link').getAttribute('href')),
    ).toEqual(golden.items.map((item, i) => (i === 10 ? item.detail_path : decisionPath(item.id))));
    expect(rows()[11]).toHaveTextContent('Release the migration?');
    expect(rows()[11]).toHaveTextContent('Decision D1, acme/app');
    expect(within(rows()[11]).getByRole('link')).toHaveAttribute('href', '/requests/acme/app/D1');
    expect(rows()[12]).toHaveTextContent('Escalation 2 · planner · acme/app#17 · 0s');
    expect(screen.getByText(/^9 pieces of work in all/)).toBeInTheDocument();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('pins the inbox wire fields behind frontend/README.md and STYLE_GUIDE.md', () => {
    expect(Object.keys(mixed).sort()).toEqual(['captain_inbox', ...Object.keys(golden)].sort());
    expect(Object.keys(mixed.captain_inbox!).sort()).toEqual([
      'closed_escalation_count',
      'escalation_completeness_notice',
      'escalations_truncated',
      'page_cut',
      'unavailable',
    ]);
    expect(Object.keys(askRow).sort()).toEqual([
      'context',
      'id',
      'kind',
      'priority',
      'repo',
      'since',
      'title',
    ]);
    expect(Object.keys(crewRow).sort()).toEqual([
      'context',
      'id',
      'kind',
      'priority',
      'repo',
      'title',
    ]);
    expect(Object.keys(askRow.context)).toEqual(['captain_request']);
    expect(Object.keys(crewRow.context)).toEqual(['crew_escalation']);
    expect(Object.keys(ask).sort()).toEqual([
      'id',
      'kind',
      'open_blocks',
      'options',
      'question',
      'raised_at',
      'raised_by',
      'raised_by_actor_kind',
      'reference',
      'repository',
      'stale',
      'state',
    ]);
    expect(Object.keys(crew).sort()).toEqual([
      'age_seconds',
      'anchor',
      'sender_role',
      'sent_sequence',
    ]);
    expect([askRow.id, crewRow.id]).toEqual(['captain_request:D1', 'crew_escalation:2']);
  });

  it('crew has no destination even with a plausible work path', async () => {
    await open(inbox([{ ...crewRow, detail_path: '/runs/r1', title: 'Hidden recommendation' }]));
    const row = rows()[0];
    expect(within(row).queryByRole('link')).toBeNull();
    expect(within(row).queryByRole('button')).toBeNull();
    expect(row).not.toHaveTextContent(/Hidden|accept|reject|ruling/i);
    for (const instruction of [
      'fishhawk_read_crew_messages',
      'GET /v0/crew-messages/2',
      'fishhawk_decide_crew_escalation',
      'POST /v0/crew-messages/2/escalation-decision',
    ]) {
      expect(row).toHaveTextContent(instruction);
    }
    expect(vi.mocked(fetch).mock.calls.map(([url]) => url)).toEqual([
      '/v0/attention?limit=500',
      '/v0/work',
    ]);
  });

  it('shows every anchor and uses the supplied age without creating work', async () => {
    const anchors = [{ run_id: 'r1' }, { repository: 'org/team/app' }, { issue_ref: 'a/b#1' }];
    requests = {
      items: anchors.map((anchor, i) => ({
        ...crew,
        sent_sequence: i + 1,
        anchor,
        age_seconds: i + 3,
      })),
    };
    await open(decisions(), work([piece()]));
    expect(
      within(needsList())
        .getAllByText(/^Escalation /)
        .map((label) => label.textContent),
    ).toEqual([
      'Escalation 1 · planner · r1 · 3s',
      'Escalation 2 · planner · org/team/app · 4s',
      'Escalation 3 · planner · a/b#1 · 5s',
    ]);
    expect(screen.getByText('Faster search')).toBeVisible();
    expect(screen.getByText(/^1 piece of work in all/)).toBeVisible();
  });

  it('keeps a nested action linked and renders hostile fields as one line of text', async () => {
    const action = {
      ...ask,
      kind: 'action',
      id: 'A3',
      repository: 'org/.team/app..',
      reference: 'org/.team/app.. A3',
      step: '<a>go</a>\n⚑\t▶\u2028\u2029\u202E\u200B\u{E0001}',
    };
    await open(inbox([{ ...askRow, context: { captain_request: action } }]));
    const link = within(needsList()).getByRole('link');
    expect(link).toHaveAttribute('href', '/requests/org/.team/app../A3');
    expect(link).toHaveTextContent('Action A3, org/.team/app..');
    expect(link).toHaveTextContent(
      '<a>go</a>\\u000A\\u2691\\u0009\\u25B6\\u2028\\u2029\\u202E\\u200B\\uE0001',
    );
    expect(link.querySelector('a')).toBeNull();
  });

  it('neutralizes header separators in request labels and crew segments', async () => {
    requests = {
      items: [
        {
          ...ask,
          repository: 'org/"a·b',
          reference: 'org/"a·b D1',
          question: 'Why?\rReply: forged',
        },
        { ...crew, sender_role: 'planner·x', anchor: { repository: 'org/\n▶' } },
      ],
    };
    await open(decisions());
    expect(rows()[0]).toHaveTextContent('Decision D1, org/\\u0022a\\u00B7b');
    expect(rows()[0]).toHaveTextContent('Why?\\u000DReply: forged');
    expect(rows()[1]).toHaveTextContent('planner\\u00B7x · org/\\u000A\\u25B6');
  });

  it.each(['org/./app', '../app', 'org/app/..', './app'])(
    'keeps %s as text without a link',
    async (repository) => {
      requests = { items: [{ ...ask, repository, reference: repository + ' D1' }] };
      await open(decisions());
      expect(needsList()).toHaveTextContent(repository);
      expect(needsList()).toHaveTextContent(ask.question!);
      expect(within(needsList()).queryByRole('link')).toBeNull();
      expect(title()).toBe('One thing needs you');
    },
  );

  it.each([
    ['bad reference', { ...crewRow, context: { crew_escalation: { ...crew, summary: 'hidden' } } }],
    ['wrong request kind', { ...askRow, context: { captain_request: crew } }],
    ['wrong crew kind', { ...crewRow, context: { crew_escalation: ask } }],
    ['future variant', { ...crewRow, kind: 'future', context: {} }],
    ['wrong outer kind', { ...askRow, kind: 'plan_gate', priority: 1 }],
    ['mislabelled crew', { ...crewRow, kind: 'plan_gate', priority: 1 }],
    ['competing contexts', { ...askRow, context: { ...askRow.context, ...crewRow.context } }],
    ['missing context', { ...askRow, context: null }],
    [
      'bearer',
      {
        ...askRow,
        context: { captain_request: { request: { ...ask, rendered: { text: 'hidden' } } } },
      },
    ],
    [
      'bare agent view',
      { ...askRow, context: { captain_request: { ...ask, rendered: { text: 'hidden' } } } },
    ],
    ['wrong text type', { ...askRow, context: { captain_request: { ...ask, question: {} } } }],
  ])('skips %s without showing the payload', async (_, item) => {
    await open(inbox([{ ...item, title: 'hidden', detail_path: '/runs/r1' }]));
    expect(title()).toBe("Couldn't check everything");
    expect(screen.getByRole('alert')).toHaveTextContent("can't be shown");
    expect(document.body).not.toHaveTextContent(/hidden|Release the migration|planner/);
    expect(screen.queryByRole('list', { name: 'Needs you' })).toBeNull();
    expect(screen.queryByRole('button')).toBeNull();
    expect(inboxCalls()).toHaveLength(0);
  });
});

describe('one ordered inbox', () => {
  it('clears the fallback timer once paging ends', async () => {
    requests = captainPage;
    await open(decisions());
    const signal = inboxCalls()[0][1]?.signal;
    await act(() => vi.advanceTimersByTimeAsync(8_001));
    expect(signal?.aborted).toBe(false);
  });

  it('shows a complete empty inbox and its neutral notice without a second read', async () => {
    await open(inbox([]));
    expect(inboxCalls()).toHaveLength(0);
    expect(screen.getByText(/Closed escalations: 0/)).toHaveTextContent(
      captainPage.escalation_completeness_notice,
    );
    expect(title()).toBe('Nothing needs you');
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('renders the paged mixed inbox after legacy attention', async () => {
    requests = captainPage;
    await open(golden);
    expect(inboxCalls().map(([url]) => url)).toEqual(['/v0/captain-requests?limit=200']);
    expect(title()).toBe('13 things need you');
    fireEvent.click(screen.getByRole('button', { name: 'Show 6 more' }));
    expect(within(rows()[11]).getByRole('link')).toHaveAttribute('href', '/requests/acme/app/D7');
    expect(rows()[12]).toHaveTextContent('Escalation 42 · planner · acme/app#17 · 2s');
    expect(screen.getByText(/^9 pieces of work in all/)).toBeVisible();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it.each([
    ['cut before tail', cut(copies(1))],
    ['cut through tail', cut([...copies(1), askRow, crewRow])],
    ['unavailable', unavailable(copies(1))],
  ])('replaces the entire snapshot from page one on %s', async (_, queue) => {
    requests = (cursor: string | null) =>
      cursor
        ? {
            items: [{ ...ask, question: 'Current question?' }],
            closed_escalation_count: 22,
            escalation_completeness_notice: 'Later',
          }
        : {
            ...captainPage,
            items: [captainPage.items[1]],
            next_cursor: 'b+/=',
            closed_escalation_count: 7,
          };
    await open(queue);
    expect(inboxCalls().map(([url]) => url)).toEqual([
      '/v0/captain-requests?limit=200',
      '/v0/captain-requests?limit=200&cursor=b%2B%2F%3D',
    ]);
    expect(title()).toBe('Three things need you');
    expect(rows()[0]).toHaveTextContent('Item 0');
    expect(rows()[1]).toHaveTextContent('Escalation 42');
    expect(rows()[2]).toHaveTextContent('Current question?');
    expect(needsList()).not.toHaveTextContent(/Release the migration|Escalation 2 /);
    expect(screen.getByText(/Closed escalations: 7/)).toHaveTextContent(
      captainPage.escalation_completeness_notice,
    );
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('keeps the first successful empty page metadata after a later failure with no prefix', async () => {
    requests = (cursor: string | null) =>
      cursor
        ? 'down'
        : { ...captainPage, items: [], closed_escalation_count: 4, next_cursor: 'more' };
    await open(cut([]));
    expect(screen.getByText(/Closed escalations: 4/)).toBeVisible();
    expectGap();
  });

  it('keeps the empty cut metadata if the first page fails', async () => {
    requests = 'down';
    await open(cut(copies(1)));
    expect(screen.getByText(/Closed escalations: 0/)).toHaveTextContent(
      captainPage.escalation_completeness_notice,
    );
    expectGap();
  });

  it('keeps the decisions and warning after an unavailable inbox and a failed paged read', async () => {
    requests = 'down';
    await open(unavailable(copies(1)));
    expect(inboxCalls()).toHaveLength(1);
    expect(screen.getByRole('alert')).toHaveTextContent('This page checks again every 30 seconds.');
    expect(needsList()).toHaveTextContent('Item 0');
    expect(screen.queryByText(/Closed escalations/)).toBeNull();
    expect(title()).toBe('At least one thing needs you');
    expectGap();
  });

  it.each([
    ['failed read', 'down'],
    [
      'unconfigured',
      new Response(JSON.stringify({ error: 'captain_requests_unconfigured' }), { status: 503 }),
    ],
    [
      'no usable page',
      (cursor: string | null) =>
        cursor
          ? 'down'
          : {
              items: [],
              next_cursor: 'x',
              closed_escalation_count: 4,
              escalation_completeness_notice: 'Replacement notice',
            },
    ],
  ])('retains the known cut prefix and metadata on %s', async (_, failure) => {
    requests = failure;
    await open(cut([askRow]));
    expect(inboxCalls()).toHaveLength(typeof failure === 'function' ? 2 : 1);
    expect(needsList()).toHaveTextContent('Release the migration?');
    expect(screen.getByText(/Closed escalations: 0/)).toHaveTextContent(
      captainPage.escalation_completeness_notice,
    );
    expectGap();
  });

  it('replaces a cut prefix with a complete empty snapshot', async () => {
    requests = { ...captainPage, items: [], closed_escalation_count: 3 };
    await open(cut([askRow]));
    expect(inboxCalls()).toHaveLength(1);
    expect(title()).toBe('Nothing needs you');
    expect(screen.getByText(/Closed escalations: 3/)).toBeVisible();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('uses only the new pages once usable entries arrive, even if a later page fails', async () => {
    requests = (cursor: string | null) =>
      cursor ? 'down' : { ...captainPage, next_cursor: 'x', closed_escalation_count: 5 };
    await open(cut([crewRow]));
    expect(rows()).toHaveLength(2);
    expect(needsList()).toHaveTextContent('Escalation 42');
    expect(needsList()).not.toHaveTextContent('Escalation 2 ');
    expect(screen.getByText(/Closed escalations: 5/)).toBeVisible();
    expectGap();
  });

  it.each([askRow, crewRow])(
    'treats a $kind tail missing metadata as incomplete, never legacy',
    async (row) => {
      await open(decisions([row]));
      expect(inboxCalls()).toHaveLength(0);
      expect(rows()).toHaveLength(1);
      expectGap();
    },
  );

  it('inbox gaps on Now prevent an exact count without affecting parked work', async () => {
    await open(inbox(copies(1), { escalations_truncated: true }));
    expect(inboxCalls()).toHaveLength(0);
    expect(title()).toBe('At least one thing needs you');
    expect(document.title).toBe('(1+) Fishhawk');
    expect(screen.getByText(/Total unknown/)).toBeVisible();
    expectGap();
    expect(within(screen.getByRole('alert')).queryByRole('link')).toBeNull();
    answers.attention = inbox([], { escalations_truncated: true });
    await nextCheck();
    expectGap();
    expect(inboxCalls()).toHaveLength(0);
  });

  it.each([{ truncated: true }, { degraded: [{ reason: 'stage_read_failed' }] }])(
    'keeps a parked gap independent of a recovered cut (%j)',
    async (gap) => {
      await open({ ...inbox(copies(1)), ...gap });
      expect(inboxCalls()).toHaveLength(0);
      expect(title()).toBe('At least one thing needs you');
      answers.attention = { ...cut(copies(1)), ...gap };
      requests = { items: [ask] };
      await nextCheck();
      expect(inboxCalls()).toHaveLength(1);
      expect(title()).toBe('At least two things need you');
      expect(screen.getByRole('alert')).toHaveTextContent('may be missing');
      expect(screen.getByRole('alert')).not.toHaveTextContent('inbox');
    },
  );

  it('preserves the stronger gap when retaining a prefix', async () => {
    requests = { items: [null] };
    await open(cut([askRow, askRow]));
    expect(rows()).toHaveLength(1);
    expectGap();
    requests = 'down';
    answers.attention = cut([askRow, { ...crewRow, context: {} }]);
    await nextCheck();
    expect(rows()).toHaveLength(1);
    expectGap();
  });

  it('keeps a known prefix when the replacement contains only unreadable entries', async () => {
    requests = { items: [{ kind: 'future' }] };
    await open(cut([crewRow]));
    expect(needsList()).toHaveTextContent('Escalation 2');
    expect(title()).toBe('At least one thing needs you');
    expect(screen.getByRole('alert')).toHaveTextContent("can't be shown");
  });

  it.each([
    [[], /^Couldn't check everything at /],
    [[askRow], /^At least one thing needed you at /],
  ])('never upgrades a partial count while offline (%j)', async (items, message) => {
    await open(inbox(items, { escalations_truncated: true }));
    answers.attention = 'down';
    await nextCheck();
    expect(title()).toMatch(message);
    expect(screen.getByRole('alert')).toHaveTextContent("can't be reached");
  });

  it('keeps escalation overflow even when the cut is refilled', async () => {
    requests = captainPage;
    await open(inbox([], { escalations_truncated: true, page_cut: true }));
    expect(inboxCalls()).toHaveLength(1);
    expect(rows()).toHaveLength(2);
    expectGap();
  });

  it('does not overwrite a read gap with a later skipped item', async () => {
    requests = (cursor: string | null) =>
      cursor
        ? { items: [{ kind: 'future' }] }
        : { items: [ask], escalations_truncated: true, next_cursor: 'x' };
    await open(decisions());
    expectGap();
    expect(screen.getByRole('alert')).not.toHaveTextContent("can't be shown");
  });

  it('keeps the first occurrence of a repeated crew sequence even on the last page', async () => {
    requests = (cursor: string | null) =>
      cursor ? { items: [{ ...crew, age_seconds: 9 }] } : { items: [crew], next_cursor: 'x' };
    await open(decisions());
    expect(rows()).toHaveLength(1);
    expect(needsList()).toHaveTextContent('app#17 · 0s');
    expectGap();
  });

  it('holds a changed server order without announcing new rows', async () => {
    await open(inbox([askRow, crewRow]));
    answers.attention = inbox([crewRow, askRow]);
    await nextCheck();
    expect(rows()[0]).toHaveTextContent('Decision D1');
    fireEvent.click(screen.getByRole('button', { name: 'Show the latest list' }));
    expect(rows()[0]).toHaveTextContent('Escalation 2');
  });

  it('keeps qualified keys across sources, holds new rows and pauses links offline', async () => {
    await open(inbox([askRow, crewRow]));
    const first = rows();
    answers.attention = decisions();
    requests = { items: [ask, crew] };
    await nextCheck();
    expect(rows()[0]).toBe(first[0]);
    expect(rows()[1]).toBe(first[1]);
    expect(screen.queryByRole('button')).toBeNull();
    requests = {
      items: [ask, crew, { ...ask, repository: 'other/team/app', reference: 'other/team/app D1' }],
    };
    await nextCheck();
    expect(rows()).toHaveLength(2);
    expect(title()).toBe('Three things need you');
    fireEvent.click(screen.getByRole('button', { name: 'Show 1 new' }));
    expect(within(rows()[2]).getByRole('link')).toHaveAttribute(
      'href',
      '/requests/other/team/app/D1',
    );
    answers.attention = 'down';
    await nextCheck();
    expect(rows()).toHaveLength(3);
    expect(within(needsList()).queryByRole('link')).toBeNull();
    expect(screen.getByRole('alert')).toHaveTextContent("can't be reached");
  });
});

describe('slow attention then hanging fallback', () => {
  it.each([
    ['cut', cut([...copies(1), askRow]), 2],
    ['legacy', decisions(copies(1)), 1],
    ['unavailable', unavailable(copies(1)), 1],
  ])(
    'aborts a %s read at 19.75 seconds and settles before the page timeout',
    async (_, queue, count) => {
      requests = 'hangs';
      await open(new Promise((resolve) => setTimeout(() => resolve(queue), 18_000)));
      expect(inboxCalls()).toHaveLength(0);
      await act(() => vi.advanceTimersByTimeAsync(19_749));
      expect(inboxCalls()).toHaveLength(1);
      const signal = inboxCalls()[0][1]?.signal;
      expect(signal?.aborted).toBe(false);
      await act(() => vi.advanceTimersByTimeAsync(1));
      expect(signal?.aborted).toBe(true);
      expect(rows()).toHaveLength(count);
      expect(rows()[0]).toHaveTextContent('Item 0');
      if (count === 2) expect(rows()[1]).toHaveTextContent(ask.question!);
      expectGap();
      await act(() => vi.advanceTimersByTimeAsync(500));
      expectGap();
      expect(screen.queryByText("Couldn't check what needs you")).toBeNull();
    },
  );

  it('does not start a read when no margin remains', async () => {
    await open(new Promise((resolve) => setTimeout(() => resolve(cut([askRow])), 19_750)));
    await act(() => vi.advanceTimersByTimeAsync(19_750));
    expect(inboxCalls()).toHaveLength(0);
    expect(needsList()).toHaveTextContent(ask.question!);
    expectGap();
  });
});
