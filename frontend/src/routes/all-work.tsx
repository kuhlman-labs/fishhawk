import { NavLink } from 'react-router';
import { api } from '@/api/client';
import type { Campaign, Run } from '@/api/types';
import { usePaginated, type PaginatedHandle } from '@/api/use-paginated';
import { Pagination } from '@/components/pagination';
import { Notice } from '@/components/ui/notice';
import { Page } from '@/components/ui/page';
import { PageTitle } from '@/components/ui/page-title';
import { Row } from '@/components/ui/row';
import { StateText } from '@/components/ui/state-text';
import { stateLabel } from '@/lib/state-labels';
import { epicName, shortTime, workName } from '@/lib/words';
import { campaignPath } from '@/work/paths';

const PAGE_SIZE = 50;

function Tabs() {
  return (
    <nav aria-label="Kinds of work" className="flex gap-6">
      {[
        ['/runs', 'Pieces of work'],
        ['/campaigns', 'Campaigns'],
      ].map(([to, label]) => (
        <NavLink
          key={to}
          to={to}
          end
          className={({ isActive }) =>
            `focus-visible:outline-ink inline-flex min-h-11 items-center underline-offset-8 focus-visible:outline-2 focus-visible:outline-offset-3 ${
              isActive ? 'font-medium underline' : 'text-muted'
            }`
          }
        >
          {label}
        </NavLink>
      ))}
    </nav>
  );
}

function List<T extends { id: string }>({
  pages,
  empty,
  row,
}: {
  pages: PaginatedHandle<T>;
  empty: string;
  row: (item: T) => React.ReactNode;
}) {
  const { state, hasNext, hasPrev, next, prev, pageIndex } = pages;
  if (state.status === 'loading') {
    return (
      <p role="status" className="text-muted">
        Loading the list…
      </p>
    );
  }
  if (state.status === 'error') {
    return (
      <Notice tone="failed">
        The list didn&apos;t load. Reload the page to try again.
        <span className="text-small text-muted block">{state.error.message}</span>
      </Notice>
    );
  }
  return (
    <>
      {state.data.items.length === 0 ? <p>{empty}</p> : <ul>{state.data.items.map(row)}</ul>}
      {(hasPrev || hasNext) && (
        <Pagination
          pageIndex={pageIndex}
          hasPrev={hasPrev}
          hasNext={hasNext}
          onPrev={prev}
          onNext={next}
        />
      )}
    </>
  );
}

export function AllWork() {
  const pages = usePaginated<Run>(
    (cursor) => api.listRuns({ limit: PAGE_SIZE, cursor: cursor ?? undefined }),
    [],
  );
  return (
    <Page>
      <header className="space-y-3">
        <PageTitle>All work</PageTitle>
        <Tabs />
      </header>
      <List
        pages={pages}
        empty="No work has started yet. It appears here when an agent picks up an issue."
        row={(run) => (
          <Row
            key={run.id}
            to={`/runs/${run.id}`}
            name={workName(run)}
            fact={`${run.repo}, started ${shortTime(run.created_at)}`}
            end={<StateText state={stateLabel(run.state)} />}
          />
        )}
      />
    </Page>
  );
}

export function AllCampaigns() {
  const pages = usePaginated<Campaign>(
    (cursor) => api.listCampaigns({ limit: PAGE_SIZE, cursor: cursor ?? undefined }),
    [],
  );
  return (
    <Page>
      <header className="space-y-3">
        <PageTitle>All work</PageTitle>
        <Tabs />
      </header>
      <List
        pages={pages}
        empty="No campaigns yet. One appears here when an epic is split into pieces of work."
        row={(campaign) => (
          <Row
            key={campaign.id}
            to={campaignPath(campaign.id)}
            name={epicName(campaign.epic_ref)}
            fact={`${campaign.repo}, started ${shortTime(campaign.created_at)}`}
            end={<StateText state={stateLabel(campaign.state)} />}
          />
        )}
      />
    </Page>
  );
}
