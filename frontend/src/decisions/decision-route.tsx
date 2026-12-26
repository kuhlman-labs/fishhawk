import type { ReactNode } from 'react';
import { Link, useParams } from 'react-router';
import { api } from '@/api/client';
import { useAsync } from '@/api/use-async';
import { Notice } from '@/components/ui/notice';
import { PageTitle } from '@/components/ui/page-title';
import { FileRequestDecision } from './file-request';

// The server's maximum, so a decision isn't reported missing because it ranks low.
const LIST_LIMIT = 500;

function Message({ title, children }: { title: string; children: ReactNode }) {
  return (
    <div className="space-y-4">
      <PageTitle>{title}</PageTitle>
      <p>{children}</p>
      <p>
        <Link to="/" className="underline underline-offset-4">
          See what needs you
        </Link>
      </p>
    </div>
  );
}

/*
 * One decision, found by its attention item id. There is no single-item
 * endpoint, so this reads the queue. An id missing from an incomplete queue is
 * reported as unconfirmed, never as already decided.
 */
export function DecisionRoute() {
  const { itemId } = useParams<{ itemId: string }>();
  const state = useAsync(() => api.listAttention({ limit: LIST_LIMIT }), [itemId]);

  if (state.status === 'loading') {
    return (
      <p role="status" className="text-muted">
        Loading the decision…
      </p>
    );
  }
  if (state.status === 'error') {
    return (
      <Message title="Couldn't load this decision">
        Fishhawk didn&apos;t answer, so nothing has been decided here. Reload the page to try again.
      </Message>
    );
  }

  const item = state.data.items.find((candidate) => candidate.id === itemId);
  if (!item) {
    return state.data.truncated || state.data.degraded.length > 0 ? (
      <Message title="Couldn't confirm this decision">
        Part of the list didn&apos;t load, so this may still be waiting for you. Reload the page to
        try again.
      </Message>
    ) : (
      <Message title="This isn't waiting for a decision">
        Someone may have answered it, or the work may have moved on.
      </Message>
    );
  }
  if (item.kind !== 'scope_amendment') {
    return (
      <Message title="Open this one from the list">
        This kind of decision doesn&apos;t have its own page yet.
      </Message>
    );
  }
  return (
    <>
      {(state.data.truncated || state.data.degraded.length > 0) && (
        <div className="mb-6">
          <Notice tone="warning">
            Part of the list didn&apos;t load. This decision is current, but others may be missing.
          </Notice>
        </div>
      )}
      <FileRequestDecision key={item.id} item={item} />
    </>
  );
}
