import { api } from '@/api/client';
import type { Run } from '@/api/types';
import { useAsync } from '@/api/use-async';
import { PartFailed } from '@/components/ui/load-state';
import { SectionTitle } from '@/components/ui/page';
import { Row } from '@/components/ui/row';
import { StateText } from '@/components/ui/state-text';
import { stateLabel } from '@/lib/state-labels';
import { shortTime, workName } from '@/lib/words';
import { workPath } from './paths';

/** Other runs for the same pull request or issue. Nothing shows when there are none. */
export function Attempts({ run }: { run: Run }) {
  const { pull_request_url: pullRequestURL, trigger_ref: triggerRef, repo } = run;
  const others = useAsync(async () => {
    if (pullRequestURL) return (await api.listRuns({ pullRequestURL, limit: 50 })).items;
    if (triggerRef) return (await api.listRuns({ repo, triggerRef, limit: 50 })).items;
    return [];
  }, [pullRequestURL, triggerRef, repo]);
  if (others.status === 'loading') return null;
  if (others.status === 'error') {
    return <PartFailed what="The list of related work" error={others.error} />;
  }
  const items = others.data.filter((r) => r.id !== run.id);
  if (items.length === 0) return null;
  return (
    <section>
      <SectionTitle>Other work on this {pullRequestURL ? 'pull request' : 'issue'}</SectionTitle>
      <ul>
        {items.map((r) => (
          <Row
            key={r.id}
            to={workPath(r.id)}
            name={workName(r)}
            fact={`Started ${shortTime(r.created_at)}`}
            end={<StateText state={stateLabel(r.state)} />}
          />
        ))}
      </ul>
    </section>
  );
}
