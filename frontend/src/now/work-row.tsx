import type { WorkItem } from '@/api/types';
import { Row } from '@/components/ui/row';
import { StateText } from '@/components/ui/state-text';
import { workStateLabel } from './work-state';

/** Finished steps, not a prediction, so there is no percentage or end time. */
function Bar({ done, total }: { done: number; total: number }) {
  const width = total > 0 ? Math.min(100, Math.max(0, (done / total) * 100)) : 0;
  return (
    <span className="mt-1 block">
      <span aria-hidden className="bg-line block h-1 overflow-hidden rounded-full">
        <span className="bg-ink block h-full" style={{ width: `${width}%` }} />
      </span>
      <span className="sr-only">
        {done} of {total} steps finished
      </span>
    </span>
  );
}

export function WorkRow({ item, linked = true }: { item: WorkItem; linked?: boolean }) {
  return (
    <Row
      to={linked ? `/runs/${item.run_id}` : undefined}
      name={item.title}
      end={<StateText state={workStateLabel(item)} />}
      fact={<Bar done={item.steps_done} total={item.steps_total} />}
    />
  );
}
