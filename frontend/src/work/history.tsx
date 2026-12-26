import { api } from '@/api/client';
import { usePaginated } from '@/api/use-paginated';
import { Pagination } from '@/components/pagination';
import { PartFailed } from '@/components/ui/load-state';
import { Row } from '@/components/ui/row';
import { renderStageEvent } from '@/implement/stage-event';
import { shortTime } from '@/lib/words';
import { entryPath } from './paths';

const PAGE_SIZE = 50;

/** Every recorded entry for a piece of work, or for one of its stages, oldest first. */
export function History({ runId, stageId }: { runId: string; stageId?: string }) {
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
            to={entryPath(runId, entry.sequence)}
            name={renderStageEvent(entry).label}
            fact={entry.actor_subject ?? entry.actor_kind ?? 'Unknown actor'}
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
