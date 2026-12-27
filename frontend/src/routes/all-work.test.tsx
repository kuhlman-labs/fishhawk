import { render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { api } from '@/api/client';
import type { Campaign, Run } from '@/api/types';
import { AllCampaigns, AllWork } from './all-work';
import { Repositories } from './repositories';

const run = (over: Partial<Run> = {}) =>
  ({ id: 'r1', repo: 'acme/app', trigger_ref: 'issue:42', state: 'running', ...over }) as Run;
const campaign = (over: Partial<Campaign> = {}) =>
  ({ id: 'c1', repo: 'acme/app', epic_ref: 'issue:7', state: 'paused', ...over }) as Campaign;
const page = <T,>(items: T[], next_cursor: string | null = null) => ({ items, next_cursor });
const show = (el: React.ReactNode) => render(<MemoryRouter>{el}</MemoryRouter>);

afterEach(() => vi.restoreAllMocks());

describe('all work', () => {
  it('names work by its issue title, then its issue number', async () => {
    vi.spyOn(api, 'listRuns').mockResolvedValue(
      page([
        run({ issue_context: { title: 'Faster search', body: '', url: '', number: 42 } }),
        run({ id: 'r2', state: 'failed' }),
      ]),
    );
    show(<AllWork />);
    const [first, second] = await screen.findAllByRole('link', { name: /acme\/app/ });
    expect(first).toHaveTextContent('Faster search');
    expect(first).toHaveAttribute('href', '/runs/r1');
    expect(first).toHaveTextContent('In progress');
    expect(second).toHaveTextContent('Issue #42');
    expect(second).toHaveTextContent('Failed');
  });

  it('offers the next page', async () => {
    vi.spyOn(api, 'listRuns').mockResolvedValue(page([run()], 'next'));
    show(<AllWork />);
    expect(await screen.findByRole('button', { name: 'Next page' })).toBeEnabled();
  });

  it("doesn't call a failed read empty", async () => {
    vi.spyOn(api, 'listRuns').mockRejectedValue(new Error('boom'));
    show(<AllWork />);
    expect(await screen.findByRole('alert')).toHaveTextContent("The list didn't load");
    expect(screen.queryByText(/No work has started/)).not.toBeInTheDocument();
  });

  it('lists campaigns in plain words', async () => {
    vi.spyOn(api, 'listCampaigns').mockResolvedValue(
      page([campaign(), campaign({ id: 'c2', state: 'awaiting_human' })]),
    );
    show(<AllCampaigns />);
    const [first, second] = await screen.findAllByRole('link', { name: /Epic #7/ });
    expect(first).toHaveAttribute('href', '/campaigns/c1');
    expect(first).toHaveTextContent('Paused');
    expect(second).toHaveTextContent('Needs a person');
  });
});

describe('repositories', () => {
  it('lists each one once, and links only names with a page', async () => {
    vi.spyOn(api, 'listRuns').mockResolvedValue(page([run(), run(), run({ repo: 'no-slash' })]));
    vi.spyOn(api, 'listCampaigns').mockResolvedValue(page([campaign({ repo: 'acme/api' })]));
    show(<Repositories />);
    const links = await screen.findAllByRole('link');
    expect(links.map((l) => l.getAttribute('href'))).toEqual([
      '/repos/acme/api',
      '/repos/acme/app',
    ]);
    expect(screen.getByText('no-slash')).toBeInTheDocument();
  });
});
