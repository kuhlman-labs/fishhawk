import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { api, ApiClientError } from '@/api/client';
import type { AuditEntry, Run, Stage } from '@/api/types';
import { RecordPage } from './record';
import { RecordEntry } from './record-entry';

const RUN = '11111111-2222-3333-4444-555555555555';
const entry = (over: Partial<AuditEntry> = {}): AuditEntry => ({
  id: `id-${over.sequence ?? 1}-${over.category ?? ''}`,
  sequence: 1,
  run_id: RUN,
  stage_id: 'stage-1',
  ts: new Date().toISOString(),
  category: 'approval_submitted',
  actor_kind: 'user',
  actor_subject: 'octocat',
  payload: { decision: 'approve' },
  prev_hash: null,
  entry_hash: 'abcdef1234567890',
  ...over,
});
const run = {
  id: RUN,
  repo: 'acme/app',
  created_at: '2026-12-26T10:00:00Z',
  issue_context: { title: 'Faster search' },
} as Run;

function open(path: string) {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <Routes>
        <Route path="/record" element={<RecordPage />} />
        <Route path="/record/runs/:runId/:sequence" element={<RecordEntry />} />
        <Route path="/record/entries/:sequence" element={<RecordEntry />} />
      </Routes>
    </MemoryRouter>,
  );
}
const serve = (...items: AuditEntry[]) =>
  vi.spyOn(api, 'listGlobalAudit').mockResolvedValue({ items, next_cursor: null });
const categoriesRead = (spy: ReturnType<typeof serve>) => spy.mock.calls.map(([p]) => p?.category);

beforeEach(() => {
  vi.restoreAllMocks();
  vi.spyOn(api, 'listRuns').mockResolvedValue({ items: [run], next_cursor: null });
  vi.spyOn(api, 'getRun').mockResolvedValue(run);
  vi.spyOn(api, 'getStage').mockResolvedValue({ id: 'stage-1', type: 'plan' } as Stage);
});
afterEach(() => vi.restoreAllMocks());

describe('/record', () => {
  it('shows each entry as a sentence with who, what work and when', async () => {
    serve(entry({ sequence: 4 }));
    open('/record');
    const link = await screen.findByRole('link', { name: /Approved the plan/ });
    expect(link).toHaveAttribute('href', `/record/runs/${RUN}/4`);
    expect(link).toHaveTextContent('octocat (person), Faster search');
    expect(screen.getByRole('heading', { name: 'Today' })).toBeInTheDocument();
    const title = screen.getByRole('heading', { level: 1, name: 'Record' });
    await waitFor(() => expect(title).toHaveFocus());
  });

  it('starts with the main events, and says what that leaves out', async () => {
    serve(
      entry({ id: 'log', category: 'trace_uploaded' }),
      entry({ id: 'new', category: 'brand_new_thing' }),
      entry({ id: 'bad', category: 'stage_failed' }),
    );
    open('/record');
    expect(await screen.findByText(/A step failed/)).toBeInTheDocument();
    expect(screen.queryByText(/activity log$/)).toBeNull();
    expect(screen.queryByText(/brand new thing/)).toBeNull();
    expect(screen.getByText(/Leaves out routine entries/)).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText('Show'), { target: { value: 'all' } });
    expect(await screen.findByText(/activity log$/)).toBeInTheDocument();
    expect(screen.getByText(/brand new thing/)).toBeInTheDocument();
  });

  it('shows an unknown category, and an entry without a run', async () => {
    serve(
      entry({ sequence: 3, category: 'brand_new_thing' }),
      entry({ sequence: 2, category: 'api_token_issued', run_id: null as never, stage_id: null }),
    );
    open('/record?show=all');
    expect(await screen.findByText(/brand new thing/)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /Created an API token/ })).toHaveAttribute(
      'href',
      '/record/entries/2?category=api_token_issued',
    );
  });

  it('reads every category of a plain-word filter', async () => {
    const spy = serve();
    open('/record?show=all');
    await screen.findByText('Nothing has been recorded yet.');
    expect(categoriesRead(spy)).toEqual([undefined]);
    spy.mockClear();
    fireEvent.change(screen.getByLabelText('Show'), { target: { value: 'merges' } });
    expect(await screen.findByText(/No entries match/)).toBeInTheDocument();
    expect(categoriesRead(spy)).toContain('pr_merged');
    expect(categoriesRead(spy)).not.toContain(undefined);
  });

  it('shows only failures under Failures', async () => {
    vi.spyOn(api, 'listGlobalAudit').mockImplementation(async (p) => ({
      items:
        p?.category === 'policy_evaluated'
          ? [
              entry({ id: 'bad', category: 'policy_evaluated', payload: { passed: false } }),
              entry({ id: 'good', category: 'policy_evaluated', payload: { passed: true } }),
            ]
          : [],
      next_cursor: null,
    }));
    open('/record?show=failures');
    expect(await screen.findByText(/failed the rules check/)).toBeInTheDocument();
    expect(screen.queryByText(/passed the rules check/)).toBeNull();
  });

  it('honors ?category= from an old link', async () => {
    const spy = serve(entry({ category: 'trace_uploaded' }));
    open('/record?category=trace_uploaded');
    await screen.findByText(/activity log/);
    expect(categoriesRead(spy)).toEqual(['trace_uploaded']);
    expect(screen.getByLabelText('Show')).toHaveDisplayValue('Only “trace uploaded”');
  });

  it('honors ?repo= and says when entries could not be placed', async () => {
    serve(entry({ sequence: 2 }), entry({ sequence: 1, run_id: 'hidden', id: 'h' }));
    vi.spyOn(api, 'getRun').mockRejectedValue(new Error('no'));
    open('/record?repo=acme/app');
    await screen.findByRole('link', { name: /Approved the plan/ });
    expect(screen.getByRole('alert')).toHaveTextContent("One entry isn't listed");
    expect(screen.getByLabelText('Repository')).toHaveValue('acme/app');
    expect(screen.getByRole('link', { name: 'Export the record' })).toHaveAttribute(
      'href',
      '/record/export?repo=acme%2Fapp',
    );
  });

  it('says there is no text search instead of offering one', async () => {
    serve();
    open('/record?show=all');
    await screen.findByText('Nothing has been recorded yet.');
    expect(screen.queryByRole('searchbox')).toBeNull();
    expect(screen.getByText(/can't search the text here/)).toBeInTheDocument();
  });

  it('shows a failure, not an empty record, and tries again', async () => {
    const spy = vi.spyOn(api, 'listGlobalAudit').mockRejectedValueOnce(new Error('boom'));
    open('/record');
    expect(await screen.findByRole('alert')).toHaveTextContent('boom');
    expect(screen.queryByText(/Nothing has been recorded/)).toBeNull();
    spy.mockResolvedValue({ items: [entry()], next_cursor: null });
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByText('Approved the plan')).toBeInTheDocument();
  });
});

describe('one entry', () => {
  const one = (e: AuditEntry) =>
    vi.spyOn(api, 'listRunAudit').mockResolvedValue({ items: [e], next_cursor: null });

  it('shows who, when, the work, the hashes and the raw data', async () => {
    one(entry({ sequence: 7, prev_hash: 'beef' }));
    open(`/record/runs/${RUN}/7`);
    expect(await screen.findByRole('heading', { level: 1 })).toHaveTextContent('Approved the plan');
    expect(screen.getByText('octocat (person)')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Faster search' })).toHaveAttribute(
      'href',
      `/runs/${RUN}`,
    );
    expect(screen.getByText('abcdef1234567890')).toBeInTheDocument();
    expect(screen.getByText('beef')).toBeInTheDocument();
    expect(screen.getByLabelText('Raw entry')).toHaveTextContent('"sequence": 7');
  });

  it("shows an agent's words as text", async () => {
    const reason = '<img src=x onerror=alert(1)> [link](javascript:alert(1))';
    one(entry({ actor_kind: 'agent', category: 'concern_waived', payload: { reason } }));
    const { container } = open(`/record/runs/${RUN}/1`);
    expect(await screen.findByText(reason)).toBeInTheDocument();
    expect(screen.getByText('Reason, written by an agent')).toBeInTheDocument();
    expect(container.querySelector('img')).toBeNull();
  });

  it('does not show a different entry in place of a missing one', async () => {
    one(entry({ sequence: 9 }));
    open(`/record/runs/${RUN}/8`);
    expect(await screen.findByRole('heading', { name: 'Entry not found' })).toBeInTheDocument();
  });

  it('finds an entry that has no run', async () => {
    const spy = serve(
      entry({ sequence: 5, category: 'api_token_issued', run_id: null as never, stage_id: null }),
    );
    open('/record/entries/5?category=api_token_issued');
    expect(await screen.findByRole('heading', { name: 'Created an API token' })).toBeVisible();
    expect(screen.getByText(/belongs to no piece of work/)).toBeInTheDocument();
    expect(categoriesRead(spy)).toEqual(['api_token_issued']);
  });

  it.each([`/record/runs/${RUN}/x`, `/record/runs/${RUN}/0`, '/record/entries/5'])(
    'refuses the incomplete address %s without a request',
    async (path) => {
      const spy = one(entry());
      open(path);
      expect(await screen.findByText(/address is incomplete/)).toBeInTheDocument();
      expect(spy).not.toHaveBeenCalled();
    },
  );

  it('says when the work does not exist', async () => {
    vi.spyOn(api, 'listRunAudit').mockRejectedValue(new ApiClientError(404, null, 'gone'));
    open(`/record/runs/${RUN}/1`);
    await waitFor(() =>
      expect(screen.getByRole('heading', { name: 'No such piece of work' })).toBeInTheDocument(),
    );
  });
});
