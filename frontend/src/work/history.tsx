import { api } from '@/api/client';
import type { Stage } from '@/api/types';
import { usePaginated } from '@/api/use-paginated';
import { Pagination } from '@/components/pagination';
import { PartFailed } from '@/components/ui/load-state';
import { Row } from '@/components/ui/row';
import { shortTime } from '@/lib/words';
import { entryPath } from '@/record/paths';
import { entryActor, entrySentence } from '@/record/sentences';

const PAGE_SIZE = 50;

interface Props {
  runId: string;
  /** Only this stage's entries. */
  stageId?: string;
  /** What is known of the run's stages, so a sentence can name the step. */
  stages?: Pick<Stage, 'id' | 'type'>[];
}

/** Every recorded entry for a piece of work, or for one of its stages, oldest first. */
export function History({ runId, stageId, stages = [] }: Props) {
  const types = new Map(stages.map((s) => [s.id, s.type]));
  const { state, hasNext, hasPrev, next, prev, pageIndex } = usePaginated(
    (cursor) => api.listRunAudit(runId, { stageId, limit: PAGE_SIZE, cursor: cursor ?? undefined }),
    [runId, stageId],
  );
  if (state.status === 'loading') {
    return (
      <p role="status" className="text-muted">
        Loading the history…
      </p>
    );
  }
  if (state.status === 'error') return <PartFailed what="The history" error={state.error} />;
  if (state.data.items.length === 0 && pageIndex === 0) return <p>Nothing is recorded yet.</p>;
  return (
    <>
      <ol>
        {state.data.items.map((entry) => (
          <Row
            key={entry.id}
            to={entryPath(entry)}
            name={entrySentence(entry, { stageType: types.get(entry.stage_id ?? '') }).text}
            fact={entryActor(entry).label}
            end={shortTime(entry.ts)}
          />
        ))}
      </ol>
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
