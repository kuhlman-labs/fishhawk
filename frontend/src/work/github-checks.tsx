import { api } from '@/api/client';
import { useAsync } from '@/api/use-async';
import { PartFailed } from '@/components/ui/load-state';
import { SectionTitle } from '@/components/ui/page';
import { Row } from '@/components/ui/row';
import { StateText } from '@/components/ui/state-text';
import type { StateLabel } from '@/lib/state-labels';

const STATES: Record<string, StateLabel> = {
  pass: { label: 'Passed', tone: 'muted' },
  fail: { label: 'Failed', tone: 'failed', mark: '✕' },
  pending: { label: 'Running', tone: 'muted' },
};
const UNKNOWN: StateLabel = { label: 'No result yet', tone: 'warning', mark: '!' };

/** The checks GitHub requires before a merge. One without a result never reads as passed. */
export function GithubChecks({ stageId }: { stageId: string }) {
  const result = useAsync(() => api.listStageChecks(stageId), [stageId]);
  if (result.status === 'loading') return null;
  const states =
    result.status === 'ok' ? new Map(result.data.items.map((c) => [c.name, c.state])) : null;
  return (
    <section>
      <SectionTitle>Checks on GitHub</SectionTitle>
      {result.status === 'error' && <PartFailed what="The checks" error={result.error} />}
      {result.status === 'ok' &&
        (result.data.declared.length === 0 ? (
          <p>Fishhawk has no required checks on record for this work.</p>
        ) : (
          <ul>
            {result.data.declared.map((name) => (
              <Row
                key={name}
                name={name}
                end={<StateText state={STATES[states?.get(name) ?? ''] ?? UNKNOWN} />}
              />
            ))}
          </ul>
        ))}
    </section>
  );
}
