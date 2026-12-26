import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, expect, it } from 'vitest';
import { fireEvent, render, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { AttentionItemCard } from './attention-item';
import { decisionPath } from '@/decisions/decision-path';
import { DECISION_VERBS, isDrivePlaneVerb } from './decision-verbs';
import type { AttentionItem, AttentionItemKind, AttentionList } from '@/api/types';

/*
 * Per-kind fixtures come from the SHARED wire golden the backend's
 * TestAttention_EndToEnd_AllSixKinds pins (testdata/wire/attention_list.json)
 * — not a hand-authored copy — so a field rename on either side of the wire
 * reddens a test here.
 */
const golden = JSON.parse(
  readFileSync(resolve(__dirname, '../../../testdata/wire/attention_list.json'), 'utf8'),
) as AttentionList;

function itemOf(kind: AttentionItemKind): AttentionItem {
  const item = golden.items.find((i) => i.kind === kind);
  if (!item) throw new Error(`golden carries no ${kind} item`);
  return item;
}

/** The golden's server-check paged concern (context.provenance server_check). */
function serverCheckItem(): AttentionItem {
  const item = golden.items.find((i) => i.context.provenance === 'server_check');
  if (!item) throw new Error('golden carries no server-check item');
  return item;
}

function renderCard(item: AttentionItem) {
  return render(
    <MemoryRouter>
      <AttentionItemCard item={item} />
    </MemoryRouter>,
  );
}

const ALL_KINDS: AttentionItemKind[] = [
  'plan_gate',
  'scope_amendment',
  'acceptance_disposition',
  'split_verdict',
  'paged_concern',
  'attend_human_led_campaign',
];

describe('<AttentionItemCard>', () => {
  it('renders the plan summary and each recorded plan-review verdict', () => {
    renderCard(itemOf('plan_gate'));
    expect(screen.getByText('Plan gate')).toBeInTheDocument();
    expect(
      screen.getByText('Add GET /v0/attention and make it the SPA home page.'),
    ).toBeInTheDocument();
    expect(screen.getByText(/claude-opus: approve · 1 concern$/)).toBeInTheDocument();
  });

  it("renders the agent's amendment reason and every requested path", () => {
    renderCard(itemOf('scope_amendment'));
    expect(screen.getByText('the registry must list the new audit category')).toBeInTheDocument();
    expect(screen.getByText('modify backend/internal/audit/categories.go')).toBeInTheDocument();
  });

  it('renders the acceptance verdict and the failing/skipped criteria counts', () => {
    renderCard(itemOf('acceptance_disposition'));
    expect(screen.getByText('failed')).toBeInTheDocument();
    expect(screen.getByText('2 failed · 1 skipped')).toBeInTheDocument();
  });

  it('names which acceptance criteria failed and each one’s failing request', () => {
    const item = itemOf('acceptance_disposition');
    const failed = item.context.failed_criteria!;
    expect(failed.length).toBeGreaterThan(0);
    const { container } = renderCard(item);
    for (const c of failed) {
      // The card shows the criterion id and the request whose response the
      // failing assertion evaluated — the decision-relevant explanation.
      expect(container).toHaveTextContent(c.id);
      if (c.path) expect(container).toHaveTextContent(c.path);
      if (c.status) expect(container).toHaveTextContent(String(c.status));
    }
  });

  it("renders a split verdict's FULL note and the re-review that recorded it resolved", () => {
    renderCard(itemOf('split_verdict'));
    expect(
      screen.getByText(
        'The retry loop never re-reads the lease, so a stale holder is never displaced.',
      ),
    ).toBeInTheDocument();
    expect(screen.getByText('fixed by the lease re-read')).toBeInTheDocument();
    expect(screen.getByText('high · correctness · implement gate')).toBeInTheDocument();
  });

  it('renders a paged concern without the split-only confirmation block', () => {
    renderCard(itemOf('paged_concern'));
    expect(
      screen.getByText('The degraded branch has no test asserting its reason string.'),
    ).toBeInTheDocument();
    expect(screen.queryByText(/recorded as resolved/i)).not.toBeInTheDocument();
  });

  // COUNTERFACTUAL (run by hand): removing the `provenance === 'server_check'`
  // conditional in ConcernContext removes the marker this test asserts → RED.
  it('marks a server-check concern from the golden as a server check (ADR-143 D1)', () => {
    const item = serverCheckItem();
    expect(item.kind).toBe('paged_concern');
    renderCard(item);
    expect(screen.getByTestId('server-check-marker')).toHaveTextContent('Server check');
    expect(screen.getByText('Check note')).toBeInTheDocument();
    expect(screen.queryByText('Reviewer note')).not.toBeInTheDocument();
  });

  it('does not mark a reviewer-raised concern as a server check', () => {
    renderCard(itemOf('paged_concern'));
    expect(itemOf('paged_concern').context.provenance).toBeUndefined();
    expect(screen.queryByTestId('server-check-marker')).not.toBeInTheDocument();
    expect(screen.getByText('Reviewer note')).toBeInTheDocument();
  });

  it("renders a human-led campaign's epic, human-led refs and next-action detail", () => {
    const item = itemOf('attend_human_led_campaign');
    renderCard(item);
    expect(screen.getByText('issue:900')).toBeInTheDocument();
    expect(screen.getByText('issue:901')).toBeInTheDocument();
    expect(screen.getByText(item.context.detail!)).toBeInTheDocument();
  });

  it('renders the split-only dispute reasons and new evidence when present', () => {
    renderCard({
      ...itemOf('split_verdict'),
      context: {
        ...itemOf('split_verdict').context,
        new_evidence: 'the lease file is re-read on every poll',
        dispute_reasons: ['reviewer B still reproduces the stale holder'],
      },
    });
    expect(screen.getByText('the lease file is re-read on every poll')).toBeInTheDocument();
    expect(screen.getByText('reviewer B still reproduces the stale holder')).toBeInTheDocument();
  });

  it.each(ALL_KINDS)(
    '%s links to the server-emitted detail_path, and to its own screen if it has one',
    (kind) => {
      const item = itemOf(kind);
      renderCard(item);
      const card = screen.getByRole('article');
      const links = within(card).getAllByRole('link');
      const own = kind === 'scope_amendment' ? [decisionPath(item.id)] : [];
      expect(links.map((l) => l.getAttribute('href'))).toEqual([...own, item.detail_path]);
    },
  );

  it.each(ALL_KINDS)('%s renders NO drive-plane verb on any button or link (collapsed)', (kind) => {
    renderCard(itemOf(kind));
    for (const el of [...screen.queryAllByRole('button'), ...screen.queryAllByRole('link')]) {
      expect(isDrivePlaneVerb(el.textContent ?? ''), `"${el.textContent}"`).toBe(false);
    }
  });

  it.each(ALL_KINDS)('%s shows a Decide control iff it has a decision endpoint', (kind) => {
    renderCard(itemOf(kind));
    const decidable = DECISION_VERBS[kind].length > 0;
    const role = kind === 'scope_amendment' ? 'link' : 'button';
    expect(!!screen.queryByRole(role, { name: /^decide$/i })).toBe(decidable);
  });

  it('expanding a decidable card reveals exactly DECISION_VERBS[kind] as submit verbs', () => {
    const { container } = renderCard(itemOf('split_verdict'));
    fireEvent.click(screen.getByRole('button', { name: /^decide$/i }));
    const verbLabels = Array.from(container.querySelectorAll('[data-decision-verb]'))
      .map((el) => (el.textContent ?? '').trim())
      .sort();
    expect(verbLabels).toEqual([...DECISION_VERBS.split_verdict].sort());
    // Still no drive-plane verb once expanded.
    for (const el of [...screen.queryAllByRole('button'), ...screen.queryAllByRole('link')]) {
      expect(isDrivePlaneVerb(el.textContent ?? '')).toBe(false);
    }
  });

  it('renders a labelled fallback, not a blank card, for a kind the client does not know', () => {
    renderCard({
      ...itemOf('plan_gate'),
      kind: 'future_kind' as unknown as AttentionItemKind,
    });
    expect(screen.getByText('Unknown item')).toBeInTheDocument();
    expect(screen.getAllByText('future_kind').length).toBeGreaterThan(0);
  });
});
