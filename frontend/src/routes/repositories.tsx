import { api } from '@/api/client';
import { useAsync } from '@/api/use-async';
import { Notice } from '@/components/ui/notice';
import { Page } from '@/components/ui/page';
import { PageTitle } from '@/components/ui/page-title';
import { Row } from '@/components/ui/row';
import { repoPath } from '@/lib/repo-path';

const RECENT = 100;

async function recentRepositories(): Promise<string[]> {
  const [runs, campaigns] = await Promise.all([
    api.listRuns({ limit: RECENT }),
    api.listCampaigns({ limit: RECENT }),
  ]);
  const names = [...runs.items, ...campaigns.items].map((item) => item.repo);
  return [...new Set(names)].sort((a, b) => a.localeCompare(b));
}

/** There is no repository list to read, so this names the ones with recent work. */
export function Repositories() {
  const state = useAsync(recentRepositories, []);
  return (
    <Page>
      <header className="space-y-3">
        <PageTitle>Repositories</PageTitle>
        <p className="text-muted">Those with recent work in Fishhawk.</p>
      </header>
      {state.status === 'loading' && (
        <p role="status" className="text-muted">
          Loading repositories…
        </p>
      )}
      {state.status === 'error' && (
        <Notice tone="failed">The list didn&apos;t load. Reload the page to try again.</Notice>
      )}
      {state.status === 'ok' &&
        (state.data.length === 0 ? (
          <p>No work has started yet, so there is nothing to list.</p>
        ) : (
          <ul>
            {state.data.map((repo) => (
              <Row key={repo} to={repoPath(repo) ?? undefined} name={repo} />
            ))}
          </ul>
        ))}
    </Page>
  );
}
