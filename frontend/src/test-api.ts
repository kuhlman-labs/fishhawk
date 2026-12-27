import { vi } from 'vitest';

/** A body, or a status number for a failed read, or "down" for no connection. */
export type Reply = unknown;

/*
 * Stubs fetch from a table of path prefixes, longest match first. An address
 * missing from the table is a 404, so a test sees every read it forgot.
 */
export function serve(table: Record<string, Reply>) {
  const paths = Object.keys(table).sort((a, b) => b.length - a.length);
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    const path = paths.find((p) => url.startsWith(p));
    const reply = path === undefined ? 404 : table[path];
    if (reply === 'down') throw new TypeError('Failed to fetch');
    if (reply instanceof Response) return reply.clone();
    if (typeof reply === 'number') {
      return new Response(JSON.stringify({ error: 'test_error', message: `status ${reply}` }), {
        status: reply,
      });
    }
    void init;
    return new Response(JSON.stringify(reply), { status: 200 });
  });
  vi.stubGlobal('fetch', fetchMock);
  return fetchMock;
}

export const list = (...items: unknown[]) => ({ items, next_cursor: null });
export const queue = (items: unknown[] = [], over = {}) => ({
  items,
  degraded: [],
  truncated: false,
  scanned_runs: 1,
  ...over,
});
