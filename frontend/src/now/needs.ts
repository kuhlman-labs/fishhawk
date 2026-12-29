import { api, ApiClientError, isCaptainRequest } from '@/api/client';
import type { CaptainRequest } from '@/api/types';
import { requestPath } from '@/requests/request-path';
import { questionFor, type QuestionRow } from './question';

/** One thing that waits for a person. */
export interface Need extends QuestionRow {
  id: string;
  repo: string;
  since?: string;
  /** The work or campaign it holds up. A captain request has none of its own. */
  work?: string;
}

export interface Needs {
  items: Need[];
  /** False when pages overlap or a list couldn't be read in full. */
  complete: boolean;
  /** Both reads finished, but this client cannot display every entry. */
  skippedOnly?: boolean;
}

// Use the largest page each route supports.
const DECISION_LIMIT = 500;
const REQUEST_LIMIT = 200;
// Both default result limits fit in twenty pages of 200.
export const MAX_REQUEST_PAGES = 20;

function requestRow(request: CaptainRequest): Need {
  const text = (request.kind === 'decision' ? request.question : request.step) ?? request.reference;
  return {
    id: request.reference,
    question: text,
    kind: request.kind === 'decision' ? 'A question for the captain' : 'A task for the captain',
    to: requestPath(request.repository, request.id),
    repo: request.repository,
    since: request.raised_at,
  };
}

// Shorter than the page's own limit, so slow requests can't hide the decisions.
const REQUESTS_TIMEOUT_MS = 8_000;

async function readRequests(): Promise<Needs> {
  const items: Need[] = [];
  const seen = new Set<string>();
  const controller = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  const deadline = new Promise<never>((_, reject) => {
    timer = setTimeout(() => {
      controller.abort();
      reject(new Error('Captain requests took too long to load.'));
    }, REQUESTS_TIMEOUT_MS);
  });
  let cursor: string | undefined;
  let skipped = false;
  let incomplete = false;
  try {
    for (let page = 0; page < MAX_REQUEST_PAGES; page++) {
      const list = await Promise.race([
        api.listCaptainRequests({ limit: REQUEST_LIMIT, cursor }, controller.signal),
        deadline,
      ]);
      for (const item of list.items) {
        if (!isCaptainRequest(item)) {
          skipped = true;
        } else if (seen.has(item.reference)) {
          // Offset pages can overlap after an insertion we never saw.
          incomplete = true;
        } else {
          seen.add(item.reference);
          items.push(requestRow(item));
        }
      }
      incomplete ||= !!list.escalations_truncated;
      cursor = list.next_cursor;
      if (!cursor)
        return { items, complete: !incomplete && !skipped, skippedOnly: skipped && !incomplete };
    }
    return { items, complete: false, skippedOnly: false };
  } catch (error) {
    // Only an unconfigured first read establishes that there are no requests.
    const none =
      !cursor &&
      error instanceof ApiClientError &&
      error.body?.error === 'captain_requests_unconfigured';
    return { items, complete: none, skippedOnly: false };
  } finally {
    clearTimeout(timer);
  }
}

/** Decisions that hold up work first, then what agents ask the captain. */
export async function loadNeeds(): Promise<Needs> {
  const [queue, requests] = await Promise.all([
    api.listAttention({ limit: DECISION_LIMIT }),
    readRequests(),
  ]);
  const decisions = queue.items.map((item) => ({
    ...questionFor(item),
    id: item.id,
    repo: item.repo,
    since: item.since,
    work: item.run_id ?? item.id,
  }));
  const queueComplete = !queue.truncated && queue.degraded.length === 0;
  return {
    items: [...decisions, ...requests.items],
    complete: queueComplete && requests.complete,
    skippedOnly: queueComplete && requests.skippedOnly,
  };
}
