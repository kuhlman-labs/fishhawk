import type { ReactNode } from 'react';
import type { AsyncState } from '@/api/use-async';
import { Notice } from '@/components/ui/notice';

/*
 * One read on a page that makes several. A failure is stated where the answer
 * would have been, and never stops the rest of the page.
 */
export function Loaded<T>({
  state,
  loading,
  failed,
  children,
}: {
  state: AsyncState<T>;
  loading: string;
  /** What didn't load, and what the page therefore can't say. */
  failed: string;
  children: (data: T) => ReactNode;
}) {
  if (state.status === 'loading') {
    return (
      <p role="status" className="text-muted">
        {loading}
      </p>
    );
  }
  if (state.status === 'error') {
    return (
      <Notice tone="warning">
        {failed}
        <span className="text-small text-muted block break-words">{state.error.message}</span>
      </Notice>
    );
  }
  return <>{children(state.data)}</>;
}
