import { api, ApiClientError } from '@/api/client';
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
  /** False when a list was cut short or part of it couldn't be read. */
  complete: boolean;
}

// The most each list returns, so the count in the title is the real one.
const DECISION_LIMIT = 500;
const REQUEST_LIMIT = 200;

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

function late(): Promise<Needs> {
  return new Promise((resolve) =>
    setTimeout(() => resolve({ items: [], complete: false }), REQUESTS_TIMEOUT_MS),
  );
}

async function readRequests(): Promise<Needs> {
  try {
    const list = await api.listCaptainRequests({ limit: REQUEST_LIMIT });
    return { items: list.items.map(requestRow), complete: !list.next_cursor };
  } catch (error) {
    // A server without this feature holds no requests, so none are missing.
    const none =
      error instanceof ApiClientError && error.body?.error === 'captain_requests_unconfigured';
    return { items: [], complete: none };
  }
}

/** Decisions that hold up work first, then what agents ask the captain. */
export async function loadNeeds(): Promise<Needs> {
  const [queue, requests] = await Promise.all([
    api.listAttention({ limit: DECISION_LIMIT }),
    Promise.race([readRequests(), late()]),
  ]);
  const decisions = queue.items.map((item) => ({
    ...questionFor(item),
    id: item.id,
    repo: item.repo,
    since: item.since,
    work: item.run_id ?? item.id,
  }));
  return {
    items: [...decisions, ...requests.items],
    complete: !queue.truncated && queue.degraded.length === 0 && requests.complete,
  };
}
