import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { fireEvent, render, screen, within } from '@testing-library/react';
import { MemoryRouter, useLocation } from 'react-router';
import { afterEach, expect, it, vi } from 'vitest';
import { App } from '@/App';
import { CSRF_COOKIE_NAME, CSRF_HEADER_NAME } from '@/api/client';
import type { AttentionList } from '@/api/types';
import { list, serve } from '@/test-api';

afterEach(() => {
  vi.unstubAllGlobals();
  document.cookie = `${CSRF_COOKIE_NAME}=; Max-Age=0; Secure; Path=/`;
});

// TestAttention_SucceededServerCheckSessionMerge sends this same waiver through the real mux.
it('follows the completed server-check waiver contract (#6876) from Needs you through the work', async () => {
  const page = JSON.parse(
    readFileSync(
      resolve(__dirname, '../../../testdata/wire/attention_list_succeeded.json'),
      'utf8',
    ),
  ) as AttentionList;
  const item = page.items[0];
  const decision = `/decisions/${item.id}`;
  const work = `/runs/${item.run_id}`;
  const waive = `/v0/concerns/${item.concern_id}/waive`;
  const run = {
    id: item.run_id,
    repo: item.repo,
    workflow_id: 'feature_change',
    workflow_sha: 'abc123',
    trigger_source: 'github_issue',
    trigger_ref: 'issue:6876',
    state: 'succeeded',
    retry_attempt: 0,
    max_retries_snapshot: 2,
    pull_request_url: 'https://github.com/acme/app/pull/7',
    issue_context: {
      title: item.title,
      number: 6876,
      body: '',
      url: 'https://github.com/acme/app/issues/6876',
    },
    created_at: item.since,
    updated_at: item.since,
  };
  const stage = {
    id: item.stage_id,
    run_id: run.id,
    sequence: 2,
    type: 'implement',
    executor: { kind: 'agent', ref: 'claude-code' },
    state: 'succeeded',
    started_at: item.since,
    ended_at: item.since,
    created_at: item.since,
    updated_at: item.since,
  };
  document.cookie = `${CSRF_COOKIE_NAME}=fixture; Secure; Path=/`;
  let waived = false;
  const requests = serve({
    '/v0/auth/me': { github_login: 'alice' },
    get '/v0/attention?limit=500'() {
      return waived ? { ...page, items: [] } : page;
    },
    '/v0/work': {
      items: [],
      shipped: [],
      total: 0,
      truncated: false,
      degraded: [],
      checked_at: item.since,
    },
    '/v0/captain-requests': list(),
    [`/v0${work}`]: run,
    [`/v0${work}/stages`]: list(stage),
    [`/v0${work}/audit`]: list(),
    [`/v0/stages/${item.stage_id}`]: stage,
    [`/v0/stages/${item.stage_id}/artifacts`]: list(),
    get [waive]() {
      waived = true;
      return { id: item.concern_id, state: 'waived' };
    },
  });
  let path = '';
  function Location() {
    path = useLocation().pathname;
    return null;
  }
  render(
    <MemoryRouter>
      <App />
      <Location />
    </MemoryRouter>,
  );

  const needs = await screen.findByRole('list', { name: 'Needs you' });
  const link = within(needs).getByRole('link');
  expect(link).toHaveAttribute('href', decision);
  fireEvent.click(link);
  expect(await screen.findByText(/An automatic check raised it/)).toBeVisible();
  expect(path).toBe(decision);
  expect(screen.getByText(item.context.note!)).toBeVisible();
  expect(screen.getByText(/Only a person signed in here can waive or defer/)).toBeVisible();
  expect(screen.getByRole('button', { name: 'Waive concern' })).toBeVisible();
  expect(screen.getByRole('button', { name: 'Defer to a follow-up' })).toBeVisible();

  fireEvent.click(screen.getByRole('link', { name: 'Open the work behind this' }));
  const build = await screen.findByRole('heading', { level: 1, name: 'Building' });
  expect(path).toBe(`${work}/stages/${item.stage_id}`);
  expect(build.closest('header')).toHaveTextContent('Done');
  fireEvent.click(screen.getByRole('link', { name: 'Back to the work' }));
  expect(await screen.findByRole('heading', { level: 1, name: item.title })).toBeVisible();
  expect(path).toBe(work);
  expect(screen.getByText('Not merged').closest('li')).toHaveTextContent('Merge');
  const waiting = screen
    .getByRole('heading', { level: 2, name: 'One thing needs you' })
    .closest('section')!;
  const again = within(waiting).getByRole('link');
  expect(again).toHaveAttribute('href', decision);
  fireEvent.click(again);
  fireEvent.change(await screen.findByLabelText('What did you check?'), {
    target: { value: 'Checked the fixture.' },
  });
  fireEvent.change(screen.getByLabelText('What is it?'), { target: { value: 'no_defect' } });
  fireEvent.click(screen.getByRole('button', { name: 'Waive concern' }));

  expect(await screen.findByRole('heading', { level: 1, name: 'Nothing needs you' })).toBeVisible();
  expect(path).toBe('/');
  expect(screen.getByText(`Waived the concern about "${item.title}".`)).toBeVisible();
  const posts = requests.mock.calls.filter(([, init]) => init?.method === 'POST');
  expect(posts).toHaveLength(1);
  const [url, init] = posts[0];
  expect(url).toBe(waive);
  expect(JSON.parse(String(init!.body))).toEqual({
    reason: 'Checked the fixture.',
    judgement: 'no_defect',
  });
  expect(new Headers(init!.headers).get(CSRF_HEADER_NAME)).toBe('fixture');
});
