import { api, ApiClientError, isCaptainRequest, isEscalationReference } from '@/api/client';
import type { AttentionItem, CaptainInbox } from '@/api/types';
import { TIMEOUT_MS } from '@/api/use-live';
import { headerValue } from '@/requests/request-text';
import { questionFor, type QuestionRow } from './question';

/** Inbox entries never add a piece of work to the total. */
export interface Need extends QuestionRow {
  id: string;
  repo?: string;
  since?: string;
  work?: string;
}

type InboxGap = 'skipped' | 'incomplete';
type InboxSummary = Pick<
  CaptainInbox,
  'closed_escalation_count' | 'escalation_completeness_notice'
>;

export interface Needs extends InboxSummary {
  items: Need[];
  parkedComplete: boolean;
  inboxGap?: InboxGap;
}

const DECISION_LIMIT = 500;
const REQUEST_LIMIT = 200;
export const MAX_REQUEST_PAGES = 20;
const REQUESTS_TIMEOUT_MS = 8_000;
const SETTLE_MS = 250;

/** Use the same qualified keys and text regardless of which list supplied the row. */
function inboxRow(value: unknown, outer?: AttentionItem): Need | undefined {
  if (isCaptainRequest(value) && (!outer || outer.kind === 'captain_request')) {
    const { repository, id, kind, question, step } = value;
    if ('rendered' in value || typeof (kind === 'decision' ? question : step) !== 'string') return;
    return {
      ...questionFor(outer ?? { kind: 'captain_request', context: { captain_request: value } }),
      id: `${repository} ${id}`,
      repo: headerValue(repository),
      since: value.raised_at,
    };
  }
  if (isEscalationReference(value) && (!outer || outer.kind === 'crew_escalation')) {
    return {
      ...questionFor(outer ?? { kind: 'crew_escalation', context: { crew_escalation: value } }),
      id: `crew_escalation:${value.sent_sequence}`,
    };
  }
}

class Inbox {
  readonly rows = new Map<string, Need>();
  gap?: InboxGap;
  summary?: InboxSummary;

  add(row: Need | undefined) {
    if (!row) this.gap ??= 'skipped';
    else if (this.rows.has(row.id)) this.gap = 'incomplete';
    else this.rows.set(row.id, row);
  }

  incomplete() {
    this.gap = 'incomplete';
    return this;
  }
}

async function readRequests(legacy: boolean, remaining: number): Promise<Inbox> {
  // Offset pages describe a new snapshot. Never splice them onto the old tail.
  const inbox = new Inbox();
  if (remaining <= 0) return inbox.incomplete();
  const controller = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  const deadline = new Promise<never>((_, reject) => {
    timer = setTimeout(
      () => {
        controller.abort();
        reject(new Error('Captain requests took too long to load.'));
      },
      Math.min(REQUESTS_TIMEOUT_MS, remaining),
    );
  });
  let cursor: string | undefined;
  try {
    for (let page = 0; page < MAX_REQUEST_PAGES; page++) {
      const list = await Promise.race([
        api.listCaptainRequests({ limit: REQUEST_LIMIT, cursor }, controller.signal),
        deadline,
      ]);
      if (page === 0) inbox.summary = list;
      for (const item of list.items) inbox.add(inboxRow(item));
      if (list.escalations_truncated) inbox.incomplete();
      cursor = list.next_cursor;
      if (!cursor) return inbox;
    }
  } catch (error) {
    // Only a legacy server with no first page can establish an absent Desk.
    if (
      legacy &&
      !cursor &&
      error instanceof ApiClientError &&
      error.body?.error === 'captain_requests_unconfigured'
    )
      return inbox;
  } finally {
    clearTimeout(timer);
  }
  return inbox.incomplete();
}

export async function loadNeeds(): Promise<Needs> {
  const started = performance.now();
  const queue = await api.listAttention({ limit: DECISION_LIMIT });
  const parked: Need[] = [];
  const meta = queue.captain_inbox;
  let inbox = new Inbox();
  for (const item of queue.items) {
    if (item.kind === 'captain_request' || item.kind === 'crew_escalation') {
      const ctx = item.context;
      inbox.add(ctx && Object.keys(ctx).length === 1 ? inboxRow(ctx[item.kind], item) : undefined);
    } else if (
      item.priority === 11 ||
      item.context?.captain_request ||
      item.context?.crew_escalation
    ) {
      // Unknown inbox variant or conflicting discriminator. Never display its title.
      inbox.add(undefined);
    } else {
      parked.push({
        ...questionFor(item),
        id: item.id,
        repo: item.repo,
        since: item.since,
        work: item.run_id ?? item.id,
      });
    }
  }
  const legacy = !meta && parked.length === queue.items.length;
  if (legacy || meta?.page_cut || meta?.unavailable) {
    const remaining = TIMEOUT_MS - (performance.now() - started) - SETTLE_MS;
    const pages = await readRequests(legacy, remaining);
    // Keep the known prefix and its metadata only if the reread failed
    // before yielding anything usable. A complete empty snapshot wins.
    if (pages.gap && !pages.rows.size && inbox.rows.size) {
      if (inbox.gap !== 'incomplete') inbox.gap = pages.gap;
    } else {
      inbox = pages;
    }
  } else if (!meta) {
    inbox.incomplete();
  }
  if (meta?.escalations_truncated) inbox.incomplete();

  const summary = inbox.summary ?? meta;
  return {
    items: [...parked, ...inbox.rows.values()],
    parkedComplete: !queue.truncated && queue.degraded.length === 0,
    inboxGap: inbox.gap,
    closed_escalation_count: summary?.closed_escalation_count,
    escalation_completeness_notice: summary?.escalation_completeness_notice,
  };
}
