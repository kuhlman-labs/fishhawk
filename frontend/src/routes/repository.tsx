import { Navigate, useLocation, useSearchParams } from 'react-router';
import { api } from '@/api/client';
import { useAsync } from '@/api/use-async';
import { Notice } from '@/components/ui/notice';
import { Page, SectionTitle } from '@/components/ui/page';
import { PageTitle } from '@/components/ui/page-title';
import { TextLink } from '@/components/ui/text-link';
import type { DecidedState } from '@/decisions/decision-path';
import { CaptainSummary } from '@/repository/captain-summary';
import { LimitsSummary } from '@/repository/limits-summary';
import { errorCode } from '@/repository/error-code';
import { Results } from '@/repository/results';
import { Rules } from '@/repository/rules';
import { useRepository, type Repository } from '@/repository/use-repository';

/*
 * The server counts whole weeks from Monday, so this asks for last week and
 * this one. This week alone would be empty every Monday.
 */
const WEEKS = 2;

/** `?tab=` picked a view before each had its own address. Old links still work. */
export function RepositoryRoute() {
  const repository = useRepository();
  const { hash } = useLocation();
  const [params] = useSearchParams();
  const tab = params.get('tab');
  if (tab === 'record' || tab === 'bridge') {
    const rest = new URLSearchParams(params);
    rest.delete('tab');
    if (tab === 'record') rest.set('repo', repository.repo);
    const to = { pathname: tab === 'record' ? '/record' : repository.commandPath, hash };
    return <Navigate to={{ ...to, search: rest.toString() }} replace />;
  }
  return <RepositoryPage key={repository.repo} {...repository} />;
}

/** What the rules and results are. Each read fails on its own. */
function RepositoryPage({ owner, name, repo, commandPath, limitsPath }: Repository) {
  const captain = useAsync(() => api.getCaptain(repo), [repo]);
  const limits = useAsync(() => api.getRepoDelegation(owner, name), [owner, name]);
  const throughput = useAsync(
    () => api.getRepoThroughput(owner, name, { weeks: WEEKS }),
    [owner, name],
  );
  const economics = useAsync(
    () => api.getRepoEconomics(owner, name, { weeks: WEEKS }),
    [owner, name],
  );
  const health = useAsync(() => api.getRepoHealth(owner, name, { weeks: WEEKS }), [owner, name]);
  const rules = useAsync(() => api.getRepoPosture(owner, name), [owner, name]);
  const decided = (useLocation().state as DecidedState | null)?.decided;

  const refused = [captain, limits, throughput, economics, health, rules].every(
    (read) => read.status === 'error' && errorCode(read.error) === 'repo_forbidden',
  );
  if (refused) {
    return (
      <Page>
        <PageTitle>You can&apos;t see {repo}</PageTitle>
        <p>
          Your account doesn&apos;t have access to this repository. Someone who manages it on GitHub
          or GitLab can give you access.
        </p>
      </Page>
    );
  }

  return (
    <Page>
      <div className="space-y-4">
        {decided && <Notice>{decided}</Notice>}
        <PageTitle>
          <span className="break-words">{repo}</span>
        </PageTitle>
        <CaptainSummary state={captain} commandPath={commandPath} />
      </div>
      <section>
        <SectionTitle>What agents may do without a person</SectionTitle>
        <LimitsSummary state={limits} limitsPath={limitsPath} />
      </section>
      <Results throughput={throughput} economics={economics} health={health} />
      <section>
        <SectionTitle>Rules in force</SectionTitle>
        <Rules state={rules} />
      </section>
      <p className="flex flex-wrap gap-x-6 gap-y-3">
        <TextLink to="/">See work in progress</TextLink>
        <TextLink to={{ pathname: '/record', search: `?repo=${encodeURIComponent(repo)}` }}>
          See the record
        </TextLink>
      </p>
    </Page>
  );
}
