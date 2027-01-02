import type { ReactNode } from 'react';
import { Link, useParams } from 'react-router';
import { api } from '@/api/client';
import type { AttentionItem } from '@/api/types';
import { useAsync } from '@/api/use-async';
import { Notice } from '@/components/ui/notice';
import { PageTitle } from '@/components/ui/page-title';
import { TextLink } from '@/components/ui/text-link';
import { evidencePath } from '@/work/paths';
import { readReviewHistory, unavailableReview } from '@/work/review-history';
import { AcceptanceDecision } from './acceptance';
import { ClarificationDecision } from './clarification';
import { ConcernDecision } from './concern';
import { FileRequestDecision } from './file-request';
import { IncompleteChangeDecision } from './incomplete-change';
import { PlanDecision } from './plan';
import { StageApprovalDecision } from './stage-approval';

// The server's maximum, so a decision isn't reported missing because it ranks low.
const LIST_LIMIT = 500;

/** Gaps in campaigns, or in work that isn't on the list. Neither is about a listed decision. */
const ELSEWHERE = new Set([
  'gate_view_budget_exhausted',
  'campaign_read_failed',
  'campaign_scan_truncated',
  'campaign_items_unreadable',
]);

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

/** The server owns the list of kinds, so an unknown one must not look decidable. */
function DecisionScreen({ item, incomplete }: { item: AttentionItem; incomplete: boolean }) {
  switch (item.kind) {
    case 'scope_amendment':
      return <FileRequestDecision item={item} />;
    case 'review_gate':
    case 'paged_concern':
    case 'split_verdict':
      return <ReviewDecision item={item} />;
    case 'acceptance_disposition':
      return <AcceptanceDecision item={item} />;
    case 'clarification':
      return <ClarificationDecision item={item} />;
    case 'scope_completeness':
      return <IncompleteChangeDecision item={item} />;
    case 'deploy_approval':
      return <StageApprovalDecision item={item} />;
    case 'plan_gate':
      return <PlanDecision item={item} incomplete={incomplete} />;
    default:
      return (
        <Message title="This can't be answered here">
          Open the work from the list to see what it needs.
        </Message>
      );
  }
}

// DecisionScreen is keyed by item. Keep the question mounted while the
// independent stage and review reads settle so focus stays with the reader.
function ReviewDecision({ item }: { item: AttentionItem }) {
  const runId = item.run_id;
  const state = useAsync(() => readReviewHistory(runId ?? ''), [runId]);
  const history =
    state.status === 'loading'
      ? undefined
      : state.status === 'ok'
        ? state.data
        : unavailableReview();
  const change = item.kind === 'review_gate';
  const identified = change ? item.stage_id && runId : item.concern_id;
  return (
    <article className="space-y-6 [overflow-wrap:anywhere]">
      {change ? (
        <StageApprovalDecision item={item} history={history} />
      ) : (
        <ConcernDecision item={item} history={history} />
      )}
      {identified && !history && (
        <p role="status" className="text-muted">
          Loading what reviewers read. The answers appear after that, or after 20 seconds at the
          latest.
        </p>
      )}
      {identified && runId && (
        <p>
          <TextLink to={evidencePath(runId)}>See all the evidence</TextLink>
        </p>
      )}
    </article>
  );
}

/*
 * One decision, found by its attention item id. There is no single-item
 * endpoint, so this reads the queue. An id missing from an incomplete queue is
 * reported as unconfirmed, never as already decided.
 */
export function DecisionRoute() {
  const { itemId } = useParams<{ itemId: string }>();
  // Don't mount a new decision against the previous route's attention list.
  return <ListedDecision key={itemId} itemId={itemId} />;
}

function ListedDecision({ itemId }: { itemId?: string }) {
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
  // The server names the work a gap belongs to. One without a name could be about this,
  // unless its reason is about something else.
  const incomplete = state.data.degraded.some((d) =>
    d.run_id ? d.run_id === item.run_id : !ELSEWHERE.has(d.reason),
  );
  return (
    <>
      {(state.data.truncated || state.data.degraded.length > 0) && (
        <div className="mb-6">
          <Notice tone="warning">
            {incomplete
              ? "Fishhawk couldn't read everything about this decision, so what you see here may leave something out."
              : "Part of the list didn't load. This decision is current, but others may be missing."}
          </Notice>
        </div>
      )}
      <DecisionScreen key={item.id} item={item} incomplete={incomplete} />
    </>
  );
}
