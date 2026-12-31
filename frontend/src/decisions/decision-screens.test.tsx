import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { App } from '@/App';
import { CSRF_COOKIE_NAME, CSRF_HEADER_NAME } from '@/api/client';
import type { AttentionItem, AttentionItemKind, AttentionList, Stage } from '@/api/types';
import { DECISION_VERBS, isDrivePlaneVerb } from '@/attention/decision-verbs';
import { latestVerdicts } from './latest-verdicts';

/*
 * The concern, acceptance and plan screens, driven from URL to request on the
 * backend's own wire fixture.
 */
const golden = JSON.parse(
  readFileSync(resolve(__dirname, '../../../testdata/wire/attention_list.json'), 'utf8'),
) as AttentionList;
const itemOf = (kind: AttentionItemKind) =>
  structuredClone(golden.items.find((i) => i.kind === kind)!);
const proposed = () =>
  structuredClone(golden.items.find((i) => i.context.waive_proposal !== undefined)!);

const NO_WORK = {
  items: [],
  shipped: [],
  total: 0,
  truncated: false,
  degraded: [],
  checked_at: '2026-09-02T00:00:00Z',
};

type Reply = { status: number; body?: unknown } | 'network-error';

const stage = {
  id: itemOf('plan_gate').stage_id,
  state: 'awaiting_approval',
  type: 'plan',
} as Stage;
const planContent = (over = {}) => ({
  plan_version: 'standard_v1',
  summary: 'Add the queue endpoint.',
  scope: {
    files: [
      { path: 'backend/attention.go', operation: 'create' },
      { path: 'docs/api.md', operation: 'modify' },
    ],
    estimated_lines_changed: 120,
  },
  approach: [{ step: 1, description: 'Write the handler.' }],
  verification: { test_strategy: 'Unit tests.', rollback_plan: 'Revert it.' },
  risks_and_assumptions: ['The scan may be slow.'],
  ...over,
});
const planArtifact = (content: unknown = planContent(), created_at = '2026-09-01T21:00:00Z') => ({
  id: created_at,
  kind: 'plan',
  schema_version: 'standard_v1',
  created_at,
  content,
});

function open(
  item: AttentionItem,
  {
    reply = { status: 200, body: {} } as Reply,
    stageReply = { status: 200, body: stage } as Reply,
    artifacts = [planArtifact()] as unknown[],
    gate = undefined as Promise<void> | undefined,
    degraded = [] as unknown[],
    captain_inbox = undefined as AttentionList['captain_inbox'],
  } = {},
) {
  const send = (r: Reply) => {
    if (r === 'network-error') throw new TypeError('Failed to fetch');
    return new Response(JSON.stringify(r.body ?? {}), {
      status: r.status,
      headers: { 'Content-Type': 'application/json' },
    });
  };
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (init?.method === 'POST') {
      await gate;
      return send(reply);
    }
    if (url === '/v0/auth/me') return send({ status: 200, body: { github_login: 'sample' } });
    if (url === '/v0/work') return send({ status: 200, body: NO_WORK });
    if (url.endsWith('/artifacts')) return send({ status: 200, body: { items: artifacts } });
    if (url.startsWith('/v0/stages/')) return send(stageReply);
    return send({
      status: 200,
      body: { items: [item], truncated: false, degraded, scanned_runs: 1, captain_inbox },
    });
  });
  vi.stubGlobal('fetch', fetchMock);
  render(
    <MemoryRouter initialEntries={[`/decisions/${item.id}`]}>
      <App />
    </MemoryRouter>,
  );
  const posts = () => fetchMock.mock.calls.filter(([, init]) => init?.method === 'POST');
  return { posts, sent: () => JSON.parse(String(posts()[0][1]!.body)) as Record<string, unknown> };
}

const title = () => screen.findByRole('heading', { level: 1 });
const type = (label: string | RegExp, value: string) =>
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
const press = (name: string) => fireEvent.click(screen.getByRole('button', { name }));
const button = (name: string) => screen.getByRole('button', { name });
const verbs = () =>
  [...document.querySelectorAll('[data-decision-verb]')].map((el) =>
    el.getAttribute('data-decision-verb'),
  );
const onQueue = () => screen.findByRole('heading', { level: 1, name: /needs? you$/ });

beforeEach(() => {
  vi.unstubAllGlobals();
  document.cookie = `${CSRF_COOKIE_NAME}=tok; Secure; Path=/`;
});
afterEach(() => vi.unstubAllGlobals());

describe('every decision screen', () => {
  const kinds: AttentionItemKind[] = ['plan_gate', 'split_verdict', 'paged_concern'];
  it.each(kinds)('%s offers exactly its declared answers and never restarts work', async (kind) => {
    open(itemOf(kind));
    const heading = await title();
    await waitFor(() => expect(heading).toHaveFocus());
    await screen.findAllByRole('button');
    expect(verbs()).toEqual([...DECISION_VERBS[kind]]);
    for (const el of [...screen.getAllByRole('button'), ...screen.getAllByRole('link')]) {
      expect(isDrivePlaneVerb(el.textContent ?? ''), `"${el.textContent}"`).toBe(false);
    }
  });

  it.each([
    ['split_verdict', 'concern_id'],
    ['plan_gate', 'stage_id'],
    ['plan_gate', 'run_id'],
  ] as const)('%s refuses to answer without its %s', async (kind, id) => {
    const { posts } = open({ ...itemOf(kind), [id]: undefined });
    expect(await screen.findByText("This can't be answered here")).toBeInTheDocument();
    expect(screen.queryByRole('button')).not.toBeInTheDocument();
    expect(posts()).toHaveLength(0);
  });
});

describe('concern', () => {
  async function judged(item: AttentionItem, options = {}) {
    const opened = open(item, options);
    await title();
    type('What is it?', 'no_defect');
    type('What did you check?', '  Ran the case by hand.  ');
    return opened;
  }

  it('offers the seven human judgements and never "unlabelled"', async () => {
    open(itemOf('split_verdict'));
    await title();
    const options = within(screen.getByLabelText('What is it?')).getAllByRole('option');
    expect(options.map((o) => (o as HTMLOptionElement).value)).toEqual([
      '',
      'defect',
      'defect_pre_existing',
      'no_defect',
      'tradeoff',
      'preference',
      'stale',
      'insufficient_evidence',
    ]);
  });

  it('needs both a judgement and what was checked', async () => {
    const { posts } = open(itemOf('split_verdict'));
    await title();
    const off = () => {
      expect(button('Waive concern')).toBeDisabled();
      expect(button('Defer to a follow-up')).toBeDisabled();
    };
    off();
    type('What is it?', 'no_defect');
    off();
    type('What did you check?', '   ');
    off();
    type('What did you check?', 'Read the code.');
    expect(button('Waive concern')).toBeEnabled();
    type('What is it?', '');
    off();
    expect(posts()).toHaveLength(0);
  });

  it('waives once, with the CSRF token, and confirms it on the list', async () => {
    const item = itemOf('paged_concern');
    const { posts, sent } = await judged(item);
    press('Waive concern');
    press('Waive concern');
    await onQueue();
    expect(screen.getByText(`Waived the concern about "${item.title}".`)).toBeVisible();
    expect(posts()).toHaveLength(1);
    expect(posts()[0][0]).toBe(`/v0/concerns/${item.concern_id}/waive`);
    expect(sent()).toEqual({ reason: 'Ran the case by hand.', judgement: 'no_defect' });
    expect(new Headers(posts()[0][1]!.headers).get(CSRF_HEADER_NAME)).toBe('tok');
  });

  it('defers only after the person names the epic', async () => {
    const item = itemOf('split_verdict');
    const { posts, sent } = await judged(item);
    press('Defer to a follow-up');
    expect(posts()).toHaveLength(0);
    expect(button('Defer to a follow-up')).toBeDisabled();
    type(/which epic/i, ' #11960 ');
    press('Defer to a follow-up');
    await onQueue();
    expect(posts()[0][0]).toBe(`/v0/concerns/${item.concern_id}/defer`);
    expect(sent()).toEqual({
      judgement: 'no_defect',
      parent_epic: '#11960',
      note: 'Ran the case by hand.',
    });
  });

  it('asks for the cost of a trade-off and sends it', async () => {
    const { sent } = await judged(itemOf('split_verdict'));
    expect(screen.queryByLabelText('What does it cost?')).not.toBeInTheDocument();
    type('What is it?', 'tradeoff');
    expect(button('Waive concern')).toBeDisabled();
    type('What does it cost?', '  ');
    expect(button('Waive concern')).toBeDisabled();
    type('What does it cost?', ' slower CI ');
    press('Waive concern');
    await onQueue();
    expect(sent()).toMatchObject({ judgement: 'tradeoff', tradeoff_cost: 'slower CI' });
  });

  it('drops a cost typed before the judgement changed', async () => {
    const { sent } = await judged(itemOf('split_verdict'));
    type('What is it?', 'tradeoff');
    type('What does it cost?', 'stray');
    type('What is it?', 'stale');
    press('Waive concern');
    await onQueue();
    expect(sent()).toEqual({ reason: 'Ran the case by hand.', judgement: 'stale' });
  });

  it.each([
    [400, 'validation_failed'],
    [403, 'concern_requires_session'],
    [422, 'concern_waive_conflict'],
  ])('keeps the question and the text after a %s', async (status, error) => {
    await judged(itemOf('split_verdict'), {
      reply: { status, body: { error, message: 'The server said no.' } },
    });
    press('Waive concern');
    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent('Your answer was not recorded. The server said no.');
    expect(alert).toHaveTextContent(error);
    expect(button('Waive concern')).toBeEnabled();
    expect(screen.getByLabelText('What did you check?')).toHaveValue('  Ran the case by hand.  ');
  });

  it.each([
    [500, 'internal_error'],
    [409, 'invalid_state_transition'],
    [502, undefined],
  ])('never says a %s %s was not recorded', async (status, error) => {
    await judged(itemOf('split_verdict'), { reply: { status, body: { error } } });
    press('Waive concern');
    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent("Couldn't confirm that your answer was recorded.");
    expect(verbs()).toEqual([]);
  });

  it('does not invite a second issue when the first may have been filed', async () => {
    await judged(itemOf('split_verdict'), {
      reply: { status: 502, body: { error: 'work_item_filing_failed' } },
    });
    press('Waive concern');
    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent("Couldn't confirm that the issue was filed.");
    expect(verbs()).toEqual([]);
  });

  it('never files a second issue after one was filed', async () => {
    await judged(itemOf('split_verdict'), {
      reply: {
        status: 500,
        body: { error: { code: 'internal_error', message: 'x', details: { filed_issue: 'URL' } } },
      },
    });
    press('Waive concern');
    expect(await screen.findByRole('alert')).toHaveTextContent('An issue was filed (URL)');
    expect(verbs()).toEqual([]);
  });

  it('shows both sides when reviewers disagree', async () => {
    const item = itemOf('split_verdict');
    item.context.confirmation_note = 'Fixed in the last commit.';
    item.context.dispute_reasons = ['Still fails on empty input.'];
    open(item);
    expect(await title()).toHaveTextContent(/^Reviewers disagree\. Waive this/);
    expect(screen.getByText('Fixed in the last commit.')).toBeInTheDocument();
    expect(screen.getByText('Still fails on empty input.')).toBeInTheDocument();
  });

  it("says who may answer an automatic check's concern, and only then", async () => {
    open(proposed());
    await title();
    expect(screen.getByText(/only a person signed in here can waive/i)).toBeInTheDocument();
  });

  it('shows no such notice or suggestion for a reviewer concern', async () => {
    open(itemOf('split_verdict'));
    await title();
    expect(screen.queryByText(/only a person signed in here/i)).not.toBeInTheDocument();
    expect(screen.queryByRole('region', { name: 'Suggested waive' })).not.toBeInTheDocument();
  });
});

describe("an agent's suggested waive", () => {
  const CHECKED = 'What did you check about the suggestion?';

  it('shows everything the agent wrote, marked as the agent’s, as text', async () => {
    const item = proposed();
    const p = item.context.waive_proposal!;
    const markup = '<img src=x onerror=alert(1)><b>bold</b>';
    p.evidence = markup;
    open(item);
    await title();
    const region = screen.getByRole('region', { name: 'Suggested waive' });
    expect(region).toHaveTextContent('The agent wrote this. Check it before you accept it.');
    for (const text of [p.reason, p.tradeoff_cost!, p.proposed_by, p.check_key, markup]) {
      expect(region).toHaveTextContent(text);
    }
    expect(region).toHaveTextContent(p.head_sha.slice(0, 12));
    expect(region.querySelector('img, b')).toBeNull();
  });

  it('is accepted only with the person’s own words, never the agent’s', async () => {
    const item = proposed();
    const p = item.context.waive_proposal!;
    const { posts, sent } = open(item);
    await title();
    expect(button('Accept suggestion')).toBeDisabled();
    expect(button('Reject suggestion')).toBeDisabled();
    expect(screen.getByLabelText(CHECKED)).toHaveValue('');
    type(CHECKED, ' Checked the fixture. ');
    press('Accept suggestion');
    press('Accept suggestion');
    await onQueue();
    expect(posts()).toHaveLength(1);
    expect(posts()[0][0]).toBe(`/v0/concerns/${item.concern_id}/waive-proposal/confirm`);
    expect(sent()).toEqual({
      proposal_sequence: p.proposal_sequence,
      reason: 'Checked the fixture.',
    });
  });

  it('leaves the concern open after a rejection', async () => {
    const item = proposed();
    const { posts, sent } = open(item);
    await title();
    type(CHECKED, 'The token is live.');
    press('Reject suggestion');
    expect(await screen.findByText(/the concern is still open/i)).toBeInTheDocument();
    expect(posts()[0][0]).toBe(`/v0/concerns/${item.concern_id}/waive-proposal/reject`);
    expect(sent()).toEqual({
      proposal_sequence: item.context.waive_proposal!.proposal_sequence,
      reason: 'The token is live.',
    });
    expect(screen.queryByRole('region', { name: 'Suggested waive' })).not.toBeInTheDocument();
    expect(verbs()).toEqual([...DECISION_VERBS.paged_concern]);
  });

  it('is withdrawn when the code has moved on, leaving the ordinary answers', async () => {
    open(proposed(), { reply: { status: 409, body: { error: 'waive_proposal_stale' } } });
    await title();
    type(CHECKED, 'Looks right.');
    press('Accept suggestion');
    expect(await screen.findByRole('alert')).toHaveTextContent(/no longer applies.*not recorded/);
    expect(screen.queryByRole('button', { name: 'Accept suggestion' })).not.toBeInTheDocument();
    expect(verbs()).toEqual([...DECISION_VERBS.paged_concern]);
  });
});

describe('failed acceptance checks', () => {
  it('offers no answer, because the server never takes one from a browser', async () => {
    const { posts } = open(itemOf('acceptance_disposition'));
    expect(await title()).toHaveTextContent('Accept this work with two failed checks?');
    expect(screen.getByText(/You can't accept this in the browser/)).toBeInTheDocument();
    expect(verbs()).toEqual([]);
    expect(posts()).toHaveLength(0);
  });

  it('names each failed check', async () => {
    const item = itemOf('acceptance_disposition');
    open(item);
    await title();
    const list = screen.getByRole('region', { name: 'Failed checks' });
    for (const c of item.context.failed_criteria!) expect(list).toHaveTextContent(c.id);
  });

  it('says when the failed checks are not known', async () => {
    const item = itemOf('acceptance_disposition');
    item.context = { verdict: 'failed', criteria_failed: 0, criteria_skipped: 3 };
    open(item);
    await title();
    expect(screen.getByText('3 checks were skipped.')).toBeInTheDocument();
    expect(screen.getByText(/didn't record which checks failed/)).toBeInTheDocument();
  });
});

describe('plan', () => {
  const approve = 'Approve plan';
  /** A plan without a rejection, whose warning would be the first alert. */
  const cleanPlan = () => {
    const item = itemOf('plan_gate');
    item.context.review_verdicts = [];
    return item;
  };

  it('shows the newest plan and what it costs to say yes', async () => {
    open(itemOf('plan_gate'), {
      artifacts: [
        planArtifact(planContent({ summary: 'Second try.' }), '2026-09-02T21:00:00Z'),
        planArtifact(planContent({ summary: 'First try.' }), '2026-09-01T21:00:00Z'),
      ],
    });
    expect(await screen.findByText('Second try.')).toBeInTheDocument();
    expect(screen.queryByText('First try.')).not.toBeInTheDocument();
    expect(screen.getByText('2 files, about 120 lines')).toBeInTheDocument();
    expect(screen.getByText('The scan may be slow.')).toBeInTheDocument();
  });

  it('approves once and confirms it', async () => {
    const item = itemOf('plan_gate');
    const { posts, sent } = open(item, {
      reply: { status: 200, body: { ...stage, state: 'succeeded' } },
    });
    await screen.findByRole('button', { name: approve });
    press(approve);
    press(approve);
    await onQueue();
    expect(screen.getByText(`Approved the plan for "${item.title}".`)).toBeVisible();
    expect(posts()).toHaveLength(1);
    expect(posts()[0][0]).toBe(`/v0/stages/${item.stage_id}/approvals`);
    expect(sent()).toEqual({ decision: 'approve', plan_artifact_id: planArtifact().id });
  });

  it('names the plan that was shown, and stops when the server has a newer one', async () => {
    const artifacts = [planArtifact()] as { id: string }[];
    const shown = artifacts[0].id;
    const { sent } = open(cleanPlan(), {
      artifacts,
      reply: { status: 409, body: { error: 'plan_changed', message: 'replaced' } },
    });
    await screen.findByRole('button', { name: approve });
    artifacts[0] = { ...artifacts[0], id: 'a-newer-plan' };
    press(approve);
    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent('The plan was revised');
    expect(alert).toHaveTextContent('Your answer was not recorded.');
    expect(sent()).toMatchObject({ plan_artifact_id: shown });
    expect(verbs()).toEqual([]);
  });

  it("doesn't blame a gap in campaigns or other work on this plan", async () => {
    open(itemOf('plan_gate'), {
      degraded: [{ reason: 'campaign_read_failed' }, { reason: 'gate_view_budget_exhausted' }],
    });
    expect(await screen.findByText(/This decision is current/)).toBeInTheDocument();
    expect(screen.queryByText(/Unknown whether there are more/)).toBeNull();
  });

  it('keeps a rejection by a persona that shares a model with another reviewer', async () => {
    const item = itemOf('plan_gate');
    item.context.review_verdicts = [
      { reviewer_model: 'opus', persona: 'architect', verdict: 'reject', concern_count: 1 },
      { reviewer_model: 'opus', verdict: 'approve', concern_count: 0 },
    ];
    open(item);
    expect(await screen.findByText(/A reviewer rejected this plan/)).toBeInTheDocument();
    expect(screen.getByText(/opus \(architect\) rejected it/)).toBeInTheDocument();
  });

  it('keeps the plan actionable beside an inbox-only gap', async () => {
    const { sent } = open(cleanPlan(), {
      captain_inbox: { unavailable: true, page_cut: false, escalations_truncated: false },
      reply: { status: 200, body: { ...stage, state: 'succeeded' } },
    });
    expect(await screen.findByText('No review is recorded.')).toBeVisible();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(button(approve)).toBeEnabled();
    press(approve);
    await onQueue();
    expect(sent()).toEqual({ decision: 'approve', plan_artifact_id: planArtifact().id });
  });

  it('says that reviews may be missing when their read failed', async () => {
    const item = itemOf('plan_gate');
    item.context.review_verdicts = [];
    open(item, { degraded: [{ reason: 'plan_reviews_unavailable', run_id: item.run_id }] });
    expect(await screen.findByText(/Unknown whether there are more/)).toBeInTheDocument();
    expect(screen.queryByText('No review is recorded.')).toBeNull();
    expect(screen.getByRole('alert')).toHaveTextContent(
      "couldn't read everything about this decision",
    );
    expect(button('Reject plan')).toBeDisabled();
    expect(button(approve)).toBeEnabled();
  });

  it('says on the button that the text becomes a condition', async () => {
    const { sent } = open(itemOf('plan_gate'), {
      reply: { status: 200, body: { ...stage, state: 'succeeded' } },
    });
    await screen.findByRole('button', { name: approve });
    type('Condition or change', ' Keep the old name. ');
    press('Approve with this condition');
    await onQueue();
    expect(screen.getByText(/with your condition\.$/)).toBeVisible();
    expect(sent()).toEqual({
      plan_artifact_id: planArtifact().id,
      decision: 'approve',
      comment: 'Keep the old name.',
    });
  });

  it('rejects only when told what should change', async () => {
    const { sent } = open(itemOf('plan_gate'), {
      reply: { status: 200, body: { ...stage, state: 'failed' } },
    });
    await screen.findByRole('button', { name: approve });
    expect(button('Reject plan')).toBeDisabled();
    type('Condition or change', '  ');
    expect(button('Reject plan')).toBeDisabled();
    type('Condition or change', 'Split it.');
    press('Reject plan');
    await onQueue();
    expect(sent()).toEqual({
      plan_artifact_id: planArtifact().id,
      decision: 'reject',
      comment: 'Split it.',
    });
  });

  it("doesn't call a plan approved while it needs more approvals", async () => {
    open(itemOf('plan_gate'), { reply: { status: 200, body: stage } });
    await screen.findByRole('button', { name: approve });
    press(approve);
    await onQueue();
    expect(screen.getByText(/^Recorded your approval.*It still needs more\.$/)).toBeVisible();
    expect(screen.queryByText(/^Approved/)).not.toBeInTheDocument();
  });

  it('reports the earlier answer when this one was not recorded', async () => {
    open(itemOf('plan_gate'), {
      reply: {
        status: 200,
        body: { ...stage, duplicate_submission: true, prior_decision: 'approve' },
      },
    });
    await screen.findByRole('button', { name: approve });
    type('Condition or change', 'Start over.');
    press('Reject plan');
    expect(await screen.findByText(/you already approved this plan/i)).toBeInTheDocument();
    expect(verbs()).toHaveLength(0);
  });

  it('warns before overruling a reviewer who rejected it', async () => {
    const item = itemOf('plan_gate');
    item.context.review_verdicts = [
      { reviewer_model: 'a', verdict: 'approve', concern_count: 0 },
      { reviewer_model: 'b', verdict: 'reject', concern_count: 2 },
    ];
    open(item);
    expect(await screen.findByText(/overrules that review/)).toBeInTheDocument();
    expect(screen.getByText(/b rejected it with 2 concerns\./)).toBeInTheDocument();
  });

  it("uses each reviewer's latest verdict", () => {
    const reject = { reviewer_model: 'a', verdict: 'reject', concern_count: 1 };
    const later = { reviewer_model: 'a', verdict: 'approve', concern_count: 0 };
    const other = { reviewer_model: 'b', verdict: 'approve', concern_count: 0 };
    expect(latestVerdicts([reject, other, later])).toEqual([later, other]);
  });

  it.each([
    ["the stage can't be read", { stageReply: { status: 500 } as Reply }],
    ['the plan is missing', { artifacts: [] }],
    ['the plan has an unknown format', { artifacts: [planArtifact({ plan_version: 'v9' })] }],
    [
      'it was already answered',
      { stageReply: { status: 200, body: { ...stage, state: 'failed' } } },
    ],
  ])('offers no answer when %s', async (_, options) => {
    const { posts } = open(itemOf('plan_gate'), options);
    expect(await screen.findByText("This can't be answered here")).toBeInTheDocument();
    expect(verbs()).toHaveLength(0);
    expect(posts()).toHaveLength(0);
  });

  it('keeps the condition after a refusal', async () => {
    open(cleanPlan(), {
      reply: { status: 403, body: { error: 'forbidden', message: 'You are not an approver.' } },
    });
    await screen.findByRole('button', { name: approve });
    type('Condition or change', 'Keep it.');
    press('Approve with this condition');
    expect(await screen.findByRole('alert')).toHaveTextContent('You are not an approver.');
    expect(screen.getByLabelText('Condition or change')).toHaveValue('Keep it.');
  });
});
