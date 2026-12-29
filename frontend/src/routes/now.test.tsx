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
          : answers.attention;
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
  it('lists every decision in the server order, linked to its screen', async () => {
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

  it('renders only known requests on a mixed captain page', async () => {
    requests = { ...captainPage, items: [...captainPage.items, future] };
    await open(decisions());
    expect(title()).toBe('At least one thing needs you');
    expect(document.title).toBe('(1+) Fishhawk');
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
    ['reference', reference],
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
    expect(title()).toBe('At least one thing needs you');
    expect(screen.getByRole('alert')).toHaveTextContent(skipped);
  });

  it('keeps requests in page order and finishes on the last allowed page', async () => {
    requests = (cursor: string | null) => {
      const page = Number(cursor) + 1;
      if (page === MAX_REQUEST_PAGES)
        return { items: [{ ...ask, id: 'D1', reference: 'acme/app D1' }] };
      return { items: page === 1 ? [ask] : [], next_cursor: String(page) };
    };
    await open(decisions());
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
    expect(title()).toBe('At least one thing needs you');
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
    expect(pages).toHaveBeenCalledTimes(MAX_REQUEST_PAGES);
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
      cursor ? failure : { items: [ask, reference], next_cursor: 'more' };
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
    requests = { items: [reference] };
    await open(decisions([], { truncated: true }));
    expect(screen.getByRole('alert')).toHaveTextContent(failed);
  });

  it('keeps an early truncation flag through the last page', async () => {
    requests = (cursor: string | null) =>
      cursor ? { items: [ask] } : { items: [], next_cursor: 'more', escalations_truncated: true };
    await open(decisions());
    expect(title()).toBe('At least one thing needs you');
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
    ['truncated and skipped entries', { items: [reference], escalations_truncated: true }],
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
