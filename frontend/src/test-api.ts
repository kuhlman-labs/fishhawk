import type { GateView } from './api/types';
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

// Raw gate-view fragments missing from the wire golden. Keep these at their
// response paths so the field inventory can check the same inputs as the UI.
export const gateFixtures = {
  concerns: {
    open: [
      {
        id: 'open-1',
        stage_kind: 'implement',
        round: 1,
        origin_review_sequence: 25,
        reviewer_model: 'first',
        severity: 'low',
        severity_clamped_from: 'high',
        quote_unverified: true,
        category: 'correctness',
        state: 'raised',
        note: 'A search result is missing.',
        new_evidence: 'The last page is empty.',
        has_suggested_patch: true,
        disputed: true,
        fixups: [
          { sequence: 26, reason: 'Retry search', outcome: 'superseded' },
          { sequence: 27, outcome: 'pushed', head_sha: 'fix', apply_path: 'agent' },
        ],
        resolutions: [
          { sequence: 29, round: 2, resolution: 'confirmed', note: 'The last page loads.' },
        ],
      },
    ],
    settled: [
      {
        id: 'closed-1',
        stage_kind: 'implement',
        state: 'addressed',
        severity: 'low',
        severity_clamped_from: 'medium',
        quote_unverified: true,
        category: 'style',
        reviewer_model: 'second',
        note: 'The label was unclear.',
        state_reason: 'The label changed.',
      },
    ],
  },
  checks: {
    live_validation: {
      pending_criteria_count: 2,
      walk_ref: '#14300',
      filing_failed: false,
      filing_incomplete: false,
    },
    gate_isolation: { path: 'container', worst_class: 'container' },
    diff_secrets_suppressed: { suppressed_hit_count: 3 },
  },
  problems: {
    live_validation: { pending_criteria_count: 1, filing_failed: true },
    gate_isolation: { path: 'container', worst_class: 'fallback' },
    history_incomplete: true,
    history_gaps: ['diff_secrets_suppressed'],
  },
  cut: {
    review_diff_truncated: {
      reason: 'runner_patch_cap',
      changed_file_count: 4,
      omitted_file_count: 2,
      omitted_files: ['partial.go', 'omitted.go'],
      omitted_files_residual: 1,
      delta_re_review: true,
      best_effort: true,
    },
  },
} satisfies Record<string, Partial<GateView>>;
