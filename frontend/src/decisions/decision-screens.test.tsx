import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { TIMEOUT_MS } from '@/api/use-live';
import { App } from '@/App';
import { CSRF_COOKIE_NAME, CSRF_HEADER_NAME } from '@/api/client';
import type { AttentionItem, AttentionItemKind, AttentionList, Stage } from '@/api/types';
import { DECISION_VERBS, isDrivePlaneVerb } from '@/attention/decision-verbs';
import { gateFixtures } from '@/test-api';
import { latestVerdicts } from './latest-verdicts';

/*
 * The concern, acceptance and plan screens, driven from URL to request on the
 * backend's own wire fixture.
 */
const golden = JSON.parse(
  readFileSync(resolve(__dirname, '../../../testdata/wire/attention_list.json'), 'utf8'),
) as AttentionList;
const gateWire = JSON.parse(
  readFileSync(resolve(__dirname, '../../../testdata/wire/gate_view.json'), 'utf8'),
);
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
  run_id: itemOf('plan_gate').run_id,
  state: 'awaiting_approval',
  type: 'plan',
} as Stage;
const planContent = (over = {}) => ({
  plan_version: 'standard_v1',
  ticket_reference: {
    type: 'github_issue',
    id: '21',
    url: 'https://github.com/acme/app/issues/21',
  },
  generated_by: { agent: 'planner', model: 'author-model', timestamp: '2026-09-01T20:00:00Z' },
  predicted_runtime_minutes: 24,
  predicted_runtime_confidence: 'medium',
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
  stage_id: stage.id,
  content_hash: 'hash',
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
    artifactList = { status: 200, body: { items: artifacts } } as Reply,
    detail = { status: 404 } as Reply,
    audit = { status: 200, body: { items: [] } } as Reply | Promise<Reply>,
    gate = undefined as Promise<void> | undefined,
    view = { ...gateWire, run_id: item.run_id } as unknown,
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
    if (url === `/v0/runs/${item.run_id}/gate-view`) return send({ status: 200, body: view });
    if (url.endsWith('/artifacts')) return send(artifactList);
    if (url.startsWith('/v0/artifacts/')) return send(detail);
    if (url.includes('/audit?')) return send(await audit);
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
  return {
    fetchMock,
    posts,
    sent: () => JSON.parse(String(posts()[0][1]!.body)) as Record<string, unknown>,
  };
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
  vi.stubEnv('TZ', 'UTC');
  vi.unstubAllGlobals();
  document.cookie = `${CSRF_COOKIE_NAME}=tok; Secure; Path=/`;
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllEnvs();
  vi.unstubAllGlobals();
});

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
    await screen.findByLabelText('What is it?');
    type('What is it?', 'no_defect');
    type('What did you check?', '  Ran the case by hand.  ');
    return opened;
  }

  it('offers the seven human judgements and never "unlabelled"', async () => {
    open(itemOf('split_verdict'));
    await screen.findByLabelText('What is it?');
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
    await screen.findByLabelText('What is it?');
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

  it('keeps a missing explanation and missing opposition explicit', async () => {
    const item = itemOf('split_verdict');
    item.context = {};
    open(item);
    await screen.findByText('Not checked');
    expect(screen.getByRole('region', { name: 'The concern' })).toHaveTextContent(
      'No explanation was recorded.',
    );
    expect(screen.getByText("Says it isn't").nextSibling).toHaveTextContent('No reason recorded.');
    expect(screen.queryByText('New evidence')).toBeNull();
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
    await screen.findByLabelText('What is it?');
    expect(screen.getByText(/only a person signed in here can waive/i)).toBeInTheDocument();
  });

  it('shows no such notice or suggestion for a reviewer concern', async () => {
    open(itemOf('split_verdict'));
    await screen.findByLabelText('What is it?');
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
    await screen.findByLabelText(CHECKED);
    const region = screen.getByRole('region', { name: 'Suggested waive' });
    expect(region).toHaveTextContent('The agent wrote this. Check it before you accept it.');
    expect(region.querySelector('dl')).toBeNull();
    const details = within(region).getByText('Who suggested this and which check it covers');
    expect(details.closest('details')?.open).toBe(false);
    expect(within(region).getByText(p.proposed_by)).not.toBeVisible();
    expect(within(region).getByText(/A real cost that we accept/)).toBeVisible();
    expect(within(region).getByText(/The matched string/)).toBeVisible();
    fireEvent.click(details);
    expect(within(region).getByText(p.proposed_by)).toBeVisible();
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
    await screen.findByLabelText(CHECKED);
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
    await screen.findByLabelText(CHECKED);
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
    await screen.findByLabelText(CHECKED);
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

const warningRow = (sequence: number, warnings: unknown) => ({
  run_id: stage.run_id,
  stage_id: stage.id,
  category: 'plan_warnings',
  sequence,
  payload: { warnings },
});
const recorded = (...items: unknown[]): Reply => ({
  status: 200,
  body: { items, next_cursor: '' },
});
const old = {
  ...planArtifact(planContent({ summary: 'The old revision.' }), '2026-09-01T21:00:00.12Z'),
  id: 'old',
};
const current = {
  ...planArtifact(
    planContent({
      summary: 'The selected revision.',
      delivery: 'partial',
      remaining_scope: 'Ship the reader.',
    }),
    '2026-09-01T21:00:00.120001Z',
  ),
  id: 'selected',
};
const metadata = { ...current, content: undefined };
const unsupported = {
  ...planArtifact(planContent({ summary: 'Unsupported revision.' }), '2026-09-01T21:00:01Z'),
  schema_version: 'v2',
};
const model = {
  implement_model: 'fast-model',
  complexity_assessed: 'medium',
  rationale: 'Few branches.',
};
const architecture = {
  decision_summary: 'Move the boundary.',
  rationale: 'Keep one writer.',
  related_adrs: ['ADR-055', 'ADR-068'],
};
const check = { id: 'ac1', statement: 'First statement.', source: 'explicit' };
const decisionReady = () => screen.findByRole('button', { name: 'Approve plan' });

function beforeAnswers(pattern: string | RegExp) {
  const content = screen.getByText(pattern);
  expect(content).toBeVisible();
  expect(content.closest('details')).toBeNull();
  expect(
    content.compareDocumentPosition(screen.getByLabelText('Condition or change')) &
      Node.DOCUMENT_POSITION_FOLLOWING,
  ).toBeTruthy();
}

it.each(['approve', 'reject'])('decides the displayed revision on %s', async (decision) => {
  const item = itemOf('plan_gate');
  item.context.plan_summary = 'Queue synopsis.';
  const detail = decision === 'reject';
  const { fetchMock, sent, posts } = open(item, {
    artifacts: [old, detail ? metadata : current, unsupported],
    detail: { status: 200, body: current },
    audit: recorded(warningRow(3, ['Other revision warning.'])),
  });
  await decisionReady();
  const reads = fetchMock.mock.calls.map(([url]) => String(url));
  expect(reads).toContain(`/v0/stages/${stage.id}`);
  expect(reads).toContain(`/v0/stages/${stage.id}/artifacts`);
  expect(reads).toContain(
    `/v0/runs/${stage.run_id}/audit?limit=500&category=plan_warnings&stage_id=${stage.id}`,
  );
  expect(reads.filter((url) => url.startsWith('/v0/artifacts/'))).toEqual(
    detail ? ['/v0/artifacts/selected'] : [],
  );
  beforeAnswers('The selected revision.');
  beforeAnswers('“Ship the reader.”');
  beforeAnswers('Other revision warning.');
  expect(screen.queryByText(/Queue synopsis|The old revision|Unsupported revision/)).toBeNull();
  if (decision === 'reject') type('Condition or change', 'Revise this.');
  press(decision === 'reject' ? 'Reject plan' : 'Approve plan');
  await onQueue();
  expect(posts()).toHaveLength(1);
  expect(posts()[0][0]).toBe(`/v0/stages/${stage.id}/approvals`);
  expect(sent()).toEqual({
    decision,
    plan_artifact_id: 'selected',
    ...(detail ? { comment: 'Revise this.' } : {}),
  });
});

describe('Evidence precedes answers', () => {
  it('shows partial delivery, architecture, child runs and recommendations above the answers', async () => {
    const child = {
      scope_hint: 'One change.',
      predicted_runtime_minutes: 12,
      predicted_runtime_confidence: 'low',
    };
    open(itemOf('plan_gate'), {
      artifacts: [
        planArtifact(
          planContent({
            delivery: 'partial',
            remaining_scope: '<em>Still needed</em>',
            new_architectural_decision: architecture,
            decomposition: {
              rationale: 'Fits in child budgets.',
              sub_plans: [
                {
                  ...child,
                  title: 'Build the index.',
                  model_recommendation: { ...model, implement_model: 'child-model' },
                },
                { ...child, title: 'Use the index.' },
              ],
            },
            model_recommendation: model,
          }),
        ),
      ],
    });
    await decisionReady();
    const warning = screen.getByText(/issue stays open after merge/).closest('[role="alert"]');
    expect(warning, 'Check frontend/STYLE_GUIDE.md and frontend/README.md').toHaveTextContent(
      '“<em>Still needed</em>”',
    );
    for (const text of [
      'Add the queue endpoint.',
      /issue stays open after merge/,
      'What remains, in the agent’s words',
      '“<em>Still needed</em>”',
      /architectural decision proposed by the agent/,
      'Move the boundary.',
      'Keep one writer.',
      /Related ADRs: ADR-055, ADR-068/,
      'Child runs (two)',
      'The agent writes, “Fits in child budgets.”',
      'Build the index.',
      'Use the index.',
      /fast-model \(medium complexity\). Few branches/,
      /child-model/,
    ])
      beforeAnswers(text);
    const list = screen.getByText('Build the index.').closest('ol')!;
    expect([...list.children].map((li) => li.textContent)).toEqual([
      expect.stringMatching(/Build the index.*child-model/),
      'Use the index.',
    ]);
    expect(screen.queryByText(/Proposed issue phases/)).toBeNull();
    expect(document.querySelector('em')).toBeNull();
    expect(screen.getByLabelText('Condition or change')).toHaveValue('');
  });
  it('shows the proposal to split the issue into phases with no related ADRs', async () => {
    open(itemOf('plan_gate'), {
      artifacts: [
        planArtifact(
          planContent({
            new_architectural_decision: { ...architecture, related_adrs: [] },
            split_proposal: {
              rationale: 'Ship in order.',
              phases: ['Expand', 'Contract'].map((title, i) => ({
                title,
                scope: { files: [planContent().scope.files[i]] },
              })),
            },
          }),
        ),
      ],
    });
    await decisionReady();
    for (const text of [
      /architectural decision proposed by the agent/,
      'Proposed issue phases (two)',
      'The agent writes, “Ship in order.”',
      'Expand',
      'Contract',
      'Move the boundary.',
      'Keep one writer.',
    ])
      beforeAnswers(text);
    expect(screen.getByText('Expand').nextElementSibling).toHaveTextContent('Contract');
    expect(screen.queryByText(/Related ADRs|Child runs|An agent will do this/)).toBeNull();
  });
  it('keeps the reason against splitting and checking gaps visible, with three counted lists one click away', async () => {
    const criteria = [
      check,
      {
        ...check,
        id: 'ac2',
        statement: 'Live statement.',
        blocking: false,
        skip_expected: true,
        expectation_basis: 'See fake test.',
        requires_live_validation: true,
      },
    ];
    const { sent } = open(itemOf('plan_gate'), {
      artifacts: [
        planArtifact(
          planContent({
            irreducible: {
              rationale: 'Must build together.',
              atomicity_basis: 'One compiler unit.',
            },
            scope_removals: [{ path: 'removed.go', reason: 'Already fixed.' }],
            verification: {
              ...planContent().verification,
              out_of_scope: ['<a>Old API</a>', 'Migrations'],
              acceptance_criteria: criteria,
            },
          }),
        ),
      ],
    });
    await decisionReady();
    for (const text of [
      'The agent says the change can’t be split',
      'Must build together.',
      'One compiler unit.',
      /expects acceptance checks to be skipped/,
      /Some checks need live validation/,
    ])
      beforeAnswers(text);
    for (const [label, contents] of [
      ['Out of scope (two)', ['<a>Old API</a>', 'Migrations']],
      ['Paths removed from scope (one)', ['removed.go', 'Already fixed.']],
      [
        'Acceptance checks (two)',
        [
          'ac1 · Blocking',
          'First statement.',
          'ac2 · Advisory',
          'Live statement.',
          'Expected to be skipped.',
          'Basis: See fake test.',
          'Requires live validation.',
        ],
      ],
      [
        'Show the steps, files and tests',
        ['Write the handler.', 'backend/attention.go', 'docs/api.md', 'Unit tests.', 'Revert it.'],
      ],
    ] as const) {
      const toggle = screen.getByText(label);
      expect(toggle).toBeVisible();
      const details = toggle.closest('details')!;
      expect(details.open).toBe(false);
      expect(details.parentElement?.closest('details')).toBeNull();
      fireEvent.click(toggle);
      expect(details.open).toBe(true);
      for (const value of contents)
        expect(within(details).getByText(value, { exact: false })).toBeVisible();
    }
    expect(screen.queryByRole('link', { name: 'Old API' })).toBeNull();
    expect(screen.getByLabelText('Condition or change')).toHaveValue('');
    type('Condition or change', 'Only my condition.');
    press('Approve with this condition');
    await onQueue();
    expect(sent().comment).toBe('Only my condition.');
  });
  it.each([
    [
      'expected skip',
      { skip_expected: true, expectation_basis: 'Fixture.' },
      /expects acceptance checks to be skipped/,
      /Some checks need live validation/,
    ],
    [
      'live validation',
      { requires_live_validation: true },
      /Some checks need live validation/,
      /expects acceptance checks to be skipped/,
    ],
  ] as const)('shows only the notice for %s', async (_, flags, shown, absent) => {
    const verification = {
      ...planContent().verification,
      acceptance_criteria: [{ ...check, ...flags }],
    };
    open(itemOf('plan_gate'), { artifacts: [planArtifact(planContent({ verification }))] });
    await decisionReady();
    beforeAnswers(shown);
    expect(screen.queryByText(absent)).toBeNull();
  });
  it('explains an explicitly omitted acceptance step', async () => {
    open(itemOf('plan_gate'), {
      artifacts: [
        planArtifact(
          planContent({
            verification: { ...planContent().verification, acceptance_surface: 'none' },
          }),
        ),
      ],
    });
    await decisionReady();
    beforeAnswers(/Approval omits the acceptance step/);
  });
});

it.each([
  {},
  {
    delivery: 'full',
    scope_removals: [],
    verification: { ...planContent().verification, acceptance_criteria: [], out_of_scope: [] },
  },
])('Ordinary plan adds no empty sections for %j', async (over) => {
  open(itemOf('plan_gate'), { artifacts: [planArtifact(planContent(over))] });
  await decisionReady();
  expect(document.querySelectorAll('article details')).toHaveLength(1);
  expect(
    screen.queryByText(
      /delivery|stays open|architectural|child runs|issue phases|recommendation|can’t be split|recorded warnings|acceptance|out of scope|removed from scope/i,
    ),
  ).toBeNull();
});

describe('Unreadable plan', () => {
  it.each([
    ['list failure', { artifactList: { status: 500 } }, /plan didn't load/],
    [
      'detail failure',
      { artifacts: [old, metadata], detail: { status: 500 } },
      /can't show this plan/,
    ],
    ['missing id', { artifacts: [old, { ...current, id: undefined }] }, /can't identify/],
    ['blank id', { artifacts: [old, { ...current, id: '  ' }] }, /can't identify/],
    ['unsupported alone', { artifacts: [unsupported] }, /can't identify/],
    [
      'newest unreadable',
      { artifacts: [old, { ...current, content: null }] },
      /can't show this plan/,
    ],
    ...[{ id: 'other' }, { run_id: 'other' }, { type: 'review' }].map(
      (over) =>
        [
          'wrong stage ' + JSON.stringify(over),
          { stageReply: { status: 200, body: { ...stage, ...over } } },
          /can't identify/,
        ] as const,
    ),
    ...[{ id: 'other' }, { stage_id: 'other' }, { kind: 'review' }, { schema_version: 'v2' }].map(
      (over) =>
        [
          'wrong detail ' + JSON.stringify(over),
          { artifacts: [old, metadata], detail: { status: 200, body: { ...current, ...over } } },
          /can't show this plan/,
        ] as const,
    ),
  ] as const)('refuses %s', async (_, options, reason) => {
    const { posts } = open(itemOf('plan_gate'), options);
    expect(await screen.findByText(reason)).toBeVisible();
    expect(screen.queryByText(/The old revision|The selected revision/)).toBeNull();
    expect(verbs()).toEqual([]);
    expect(posts()).toHaveLength(0);
  });
  it.each([
    ['summary', { summary: [] }],
    ['files', { scope: { files: [{ path: 'good.go', operation: 'modify' }, null] } }],
    ['line estimate', { scope: { ...planContent().scope, estimated_lines_changed: '100' } }],
    ['steps', { approach: null }],
    ['risks', { risks_and_assumptions: [null] }],
    ['verification', { verification: 4 }],
    ['tests', { verification: { ...planContent().verification, test_strategy: '' } }],
    ['rollback', { verification: { ...planContent().verification, rollback_plan: 1 } }],
    ['delivery', { delivery: 'other' }],
    ['delivery', { remaining_scope: 'stray' }],
    ['remaining scope', { delivery: 'partial' }],
    ['remaining scope', { delivery: 'partial', remaining_scope: '  ' }],
    [
      'architectural decision',
      { new_architectural_decision: { ...architecture, related_adrs: ['ADR-1', false] } },
    ],
    [
      'child runs',
      { decomposition: { rationale: 'Many files.', sub_plans: [{ title: 'First' }, {}] } },
    ],
    [
      'issue phases',
      { split_proposal: { rationale: 'Many files.', phases: [{ title: 'First' }, null] } },
    ],
    [
      'issue phases',
      { split_proposal: { rationale: ' ', phases: [{ title: 'First' }, { title: 'Second' }] } },
    ],
    ['reason the change cannot be split', { irreducible: null }],
    ['scope removals', { scope_removals: [{}] }],
    [
      'exclusions',
      {
        verification: { ...planContent().verification, out_of_scope: ['Readable exclusion', null] },
      },
    ],
    [
      'acceptance checks',
      { verification: { ...planContent().verification, acceptance_criteria: [check, null] } },
    ],
  ] as const)('unreadable deciding field %s offers no answer for %j', async (gap, over) => {
    const { posts } = open(itemOf('plan_gate'), {
      artifacts: [old, planArtifact(planContent(over), '2026-09-02T00:00:00Z')],
      audit: recorded(warningRow(2, ['partial: stale warning'])),
    });
    expect(await screen.findByText("This can't be answered here")).toBeVisible();
    expect(await screen.findByText('partial: stale warning')).toBeVisible();
    expect(screen.getByText(/couldn't read the whole plan/)).toHaveTextContent('Check ' + gap);
    expect(
      screen.queryByText(/The old revision|What remains|The agent writes, “”|None. The plan names/),
    ).toBeNull();
    if (gap === 'remaining scope') {
      const partial = screen.getByText('Partial delivery. The issue stays open after merge.');
      expect(partial).toBeVisible();
      expect(partial.closest('[role="alert"]')?.querySelector('blockquote')).toBeNull();
      expect(screen.queryByRole('button', { name: /Approve plan|Reject plan/ })).toBeNull();
    }
    if (gap === 'files') expect(screen.getByText('File count unknown')).toBeVisible();
    if (gap === 'child runs' || gap === 'issue phases')
      expect(screen.getByText(/\(incomplete\)/)).toBeVisible();
    if (gap === 'exclusions' || gap === 'acceptance checks') {
      fireEvent.click(screen.getByText(/\(incomplete\)/));
      expect(
        screen.getByText(gap === 'exclusions' ? 'Readable exclusion' : 'First statement.'),
      ).toBeVisible();
    }
    expect(screen.queryByRole('textbox')).toBeNull();
    expect(verbs()).toEqual([]);
    expect(posts()).toHaveLength(0);
  });
  it('keeps readable checks without guessing an invalid blocking flag', async () => {
    const { posts } = open(itemOf('plan_gate'), {
      artifacts: [
        planArtifact(
          planContent({
            verification: {
              ...planContent().verification,
              acceptance_criteria: [{ ...check, blocking: null }],
            },
          }),
        ),
      ],
    });
    fireEvent.click(await screen.findByText('Acceptance checks (incomplete)'));
    expect(screen.getByText('ac1 · Blocking status unknown')).toBeVisible();
    expect(screen.getByText('First statement.')).toBeVisible();
    expect(verbs()).toEqual([]);
    expect(posts()).toHaveLength(0);
  });
  it('allows answers alongside a model-only gap', async () => {
    open(itemOf('plan_gate'), {
      artifacts: [planArtifact(planContent({ model_recommendation: null }))],
    });
    expect(await decisionReady()).toBeEnabled();
    beforeAnswers(/Check model recommendation/);
  });
});

describe('warnings remain advisory', () => {
  it.each([
    [
      'success',
      recorded(warningRow(7, ['new.kind <x>']), warningRow(1, ['Old warning'])),
      false,
      true,
    ],
    ['failure', 'network-error', true, false],
    [
      'truncation',
      { status: 200, body: { items: [warningRow(1, ['Old warning'])], next_cursor: 'more' } },
      true,
      false,
    ],
    [
      'mixed',
      recorded(warningRow(7, ['new.kind <x>', { text: 'Other format' }, null])),
      true,
      true,
    ],
    ['corrupt newest', recorded(warningRow(1, ['Old warning']), warningRow(7, null)), true, false],
  ] as const)('waits for %s before offering answers', async (name, reply, gap, shown) => {
    const pending = Promise.withResolvers<Reply>();
    open(itemOf('plan_gate'), { audit: pending.promise });
    expect(await screen.findByText('Loading recorded warnings…')).toBeVisible();
    expect(screen.getByText('Add the queue endpoint.')).toBeVisible();
    expect(verbs()).toEqual([]);
    pending.resolve(reply);
    expect(await decisionReady()).toBeEnabled();
    beforeAnswers('Add the queue endpoint.');
    beforeAnswers(/A reviewer rejected this plan/);
    expect(screen.queryByText('Old warning')).toBeNull();
    if (shown) {
      beforeAnswers(/Latest warnings recorded for this step.*another revision/);
      beforeAnswers('new.kind <x>');
    } else expect(screen.queryByText(/Latest warnings/)).toBeNull();
    if (name === 'mixed') beforeAnswers('Other format');
    if (gap) beforeAnswers(/couldn't read all recorded warnings. Reload/);
    else expect(screen.queryByText(/couldn't read all recorded warnings/)).toBeNull();
    expect(screen.queryByText(/issue stays open/)).toBeNull();
  });
  it('keeps a missing review and a failed warning read separate', async () => {
    const item = itemOf('plan_gate');
    open(item, {
      audit: { status: 503 },
      degraded: [{ reason: 'plan_reviews_unavailable', run_id: item.run_id }],
    });
    await decisionReady();
    beforeAnswers(/couldn't read all recorded warnings/);
    beforeAnswers(/Unknown whether there are more/);
    beforeAnswers(/A reviewer rejected this plan/);
  });
  it('releases answers at the deadline and ignores a late warning', async () => {
    vi.useFakeTimers();
    const pending = Promise.withResolvers<Reply>();
    await act(async () => {
      open(itemOf('plan_gate'), { audit: pending.promise });
    });
    await act(() => vi.advanceTimersByTimeAsync(TIMEOUT_MS - 1));
    expect(screen.getByText('Loading recorded warnings…')).toBeVisible();
    expect(verbs()).toEqual([]);
    await act(() => vi.advanceTimersByTimeAsync(1));
    expect(button('Approve plan')).toBeEnabled();
    beforeAnswers(/couldn't read all recorded warnings/);
    await act(async () => pending.resolve(recorded(warningRow(3, ['Late warning']))));
    expect(screen.queryByText('Late warning')).toBeNull();
    beforeAnswers(/couldn't read all recorded warnings/);
  });
});

// The parked stage differs from both review starts. The same reviewer returned
// for the full second round, then a late result arrived for the first one.
function concernView(item: AttentionItem) {
  const view = structuredClone(gateWire);
  view.run_id = item.run_id;
  const [first, second] = view.review_history.rounds;
  first.reviewed_head.inventory_best_effort = false;
  first.verdicts[1].head_sha = 'confirmed-head';
  second.reviewed_head = {
    ...second.reviewed_head,
    patch_rendered: true,
    full_file_count: 2,
    omitted_files: [],
    sha: 'unrelated-head',
  };
  second.verdicts.push({ ...second.verdicts[0], sequence: 45, head_sha: 'unrelated-head' });
  view.open = [
    {
      ...gateFixtures.concerns.open[0],
      id: 'another-concern',
      origin_review_sequence: 26,
      resolutions: [{ sequence: 45, resolution: 'confirmed', note: 'Another concern.' }],
    },
    {
      ...gateFixtures.concerns.open[0],
      id: item.concern_id,
      round: 2,
      category: item.context.category,
      note: item.context.note,
    },
  ];
  return view;
}
const fact = (name: string) => screen.getByText(name).nextElementSibling!;

describe.each(['paged_concern', 'split_verdict'] as const)('review attribution on %s', (kind) => {
  it('follows the raising verdict', async () => {
    const item = itemOf(kind);
    const view = concernView(item);
    const { fetchMock } = open(item, { view });
    const row = (await screen.findByText('Not checked')).nextElementSibling!;
    expect(row).toHaveTextContent('In round one, two files were not fully shown to reviewers.');
    expect(row).toHaveTextContent('The review that raised this concern was in round one.');
    expect(row).toHaveTextContent('wip');
    expect(row).not.toHaveTextContent(/unrelated-head|No files were left out/);
    expect(screen.getAllByText(/two files were not fully shown/)).toHaveLength(1);
    expect(
      screen.getAllByText(/Fishhawk doesn't judge whether later reviews covered them/),
    ).toHaveLength(1);
    fireEvent.click(within(row).getByText('Files in round one'));
    expect(within(row).getByText('partial.go')).toBeVisible();
    expect(within(row).getByText('omitted.go')).toBeVisible();
    expect(
      fetchMock.mock.calls.filter(([url]) => String(url).includes('gate-view')).map(([url]) => url),
    ).toEqual([`/v0/runs/${item.run_id}/gate-view`]);
  });
  it('keeps the category, explanation and new evidence with this concern when attention omits them', async () => {
    const item = itemOf(kind);
    item.context = {};
    const view = concernView(item);
    const row = view.open[1];
    row.category = 'test_coverage';
    row.note = 'A branch was missed.';
    row.new_evidence = 'One missing assertion.';
    open(item, { view });
    await screen.findByText('Not checked');
    const region = screen.getByRole('region', { name: 'The concern' });
    expect(region).toHaveTextContent(row.note);
    if (kind === 'split_verdict') {
      expect(region).toHaveTextContent('test coverage');
      expect(region).toHaveTextContent(row.new_evidence);
    } else {
      expect(fact('About')).toHaveTextContent('test coverage');
      expect(fact('New evidence')).toHaveTextContent(row.new_evidence);
    }
  });
  it('shows other gaps separately from the complete raising review', async () => {
    const item = itemOf(kind);
    const view = concernView(item);
    view.open[1].origin_review_sequence = 26;
    open(item, { view });
    await screen.findByText('Not checked');
    const row = fact('Not checked');
    expect(row).toHaveTextContent('round two');
    expect(row).toHaveTextContent('No files were left out or shown only in part.');
    expect(row).not.toHaveTextContent('round one');
    expect(screen.getByText(/In round one, two files/)).toBeVisible();
  });
  it('names a fix-up-only raising review even with a complete file list', async () => {
    const item = itemOf(kind);
    const view = concernView(item);
    view.open[1].origin_review_sequence = 26;
    view.review_history.rounds[1].fixup_only = true;
    open(item, { view });
    await screen.findByText('Not checked');
    expect(fact('Not checked')).toHaveTextContent('Reviewers read only the fix-up in round two.');
    expect(fact('Not checked')).not.toHaveTextContent(/No files were left out|whole change/);
  });
  it.each([
    'missing row',
    'absent origin',
    'unmatched verdict',
    'different supplemental head',
    'missing inventory',
    'plan',
    'automatic check',
    'duplicate sequence',
    'wrong stage',
  ])('does not borrow a different review for %s', async (reason) => {
    const item = itemOf(kind);
    const view = concernView(item);
    const row = view.open[1];
    const first = view.review_history.rounds[0];
    let expected = 'The review that raised this concern is unknown.';
    switch (reason) {
      case 'missing row':
        view.open.pop();
        break;
      case 'absent origin':
        delete row.origin_review_sequence;
        break;
      case 'unmatched verdict':
        row.origin_review_sequence = 31;
        break;
      case 'different supplemental head':
        first.verdicts[0].head_sha = 'elsewhere';
        expected = 'File coverage for the review that raised this concern is unknown.';
        break;
      case 'missing inventory':
        first.reviewed_head = { status: 'recorded', sha: 'first' };
        expected = 'File coverage in round one is unknown.';
        break;
      case 'plan':
        row.stage_kind = 'plan';
        expected = 'A plan review raised this concern.';
        break;
      case 'automatic check':
        item.context.provenance = 'server_check';
        expected = 'There is no review to link to this automatic check.';
        break;
      case 'duplicate sequence':
        view.review_history.rounds[1].verdicts[0].sequence = 25;
        break;
      case 'wrong stage':
        first.verdicts[0].stage_id = 'other-step';
        break;
    }
    open(item, { view });
    await screen.findByText('Not checked');
    const unchecked = fact('Not checked');
    expect(unchecked).toHaveTextContent(expected);
    expect(unchecked).not.toHaveTextContent(
      /No files were left out|not fully shown|round two|unrelated-head|wip|extra/,
    );
    expect(button('Waive concern')).toBeDisabled();
    expect(screen.getByLabelText('What is it?')).toHaveValue('');
  });
  it.each([true, false])(
    'keeps lowered severity, unverified quotes and suggested patches with the matched concern (present = %s)',
    async (present) => {
      const item = itemOf(kind);
      const view = concernView(item);
      view.open[present ? 0 : 1] = {
        ...view.open[present ? 0 : 1],
        severity_clamped_from: undefined,
        quote_unverified: false,
        has_suggested_patch: false,
      };
      open(item, { view });
      await screen.findByText('Not checked');
      const region = screen.getByRole('region', { name: 'The concern' });
      expect(region).toHaveTextContent(item.context.note!);
      if (present) {
        expect(
          within(region).getByText('Fishhawk lowered the severity from high to low.'),
        ).toBeVisible();
        expect(
          within(region).getByText('Fishhawk could not verify the quoted passage.'),
        ).toBeVisible();
        const patch = within(region).getByText('The reviewer suggested a patch.');
        expect(patch).not.toBeVisible();
        fireEvent.click(within(region).getByText('Concern details'));
        expect(patch).toBeVisible();
      } else {
        expect(region).not.toHaveTextContent(
          /lowered the severity|quoted passage|suggested a patch/,
        );
        expect(within(region).queryByText('Concern details')).toBeNull();
      }
    },
  );
});

describe('the two sides of a split verdict', () => {
  const item = itemOf('split_verdict');
  item.context.dispute_reasons = ['The last row is still missing.', 'The cursor repeats.'];
  const confirmed = { resolution: 'confirmed', sequence: 29, note: 'The last page loads.' };
  const older = { resolution: 'confirmed', sequence: 26, note: 'Older confirmation.' };
  it.each([
    ['newer only in gate', older.note, [older, confirmed]],
    ['newer only in attention', 'A newer confirmation.', [confirmed]],
    [
      'equal notes on different sequences',
      confirmed.note,
      [{ ...older, note: confirmed.note }, confirmed],
    ],
    [
      'later reopen',
      older.note,
      [confirmed, { sequence: 45, resolution: 'reopened', note: 'Reopened.' }],
    ],
  ] as const)(
    'keeps a confirmation with its own version (%s)',
    async (_, confirmation_note, resolutions) => {
      const view = concernView(item);
      view.open[1].resolutions = resolutions;
      open({ ...item, context: { ...item.context, confirmation_note } }, { view });
      await screen.findByText('Not checked');
      const fixed = fact("Says it's fixed");
      expect(fixed).toHaveTextContent(confirmed.note);
      expect(fixed).toHaveTextContent('Version: confirmed-head.');
      expect(fixed).not.toHaveTextContent(
        /unrelated-head|Reopened|Older confirmation|A newer confirmation|Another concern/,
      );
      for (const reason of item.context.dispute_reasons!)
        expect(fact("Says it isn't")).toHaveTextContent(reason);
      expect(screen.getAllByText(confirmed.note)).toHaveLength(1);
    },
  );
  it.each([
    'no note',
    'attention only',
    'blank gate note',
    'missing verdict',
    'ambiguous verdict',
    'unmatched collision',
    'unknown head',
    'plan confirmation',
    'check confirmation',
  ])('keeps the version unknown for %s', async (reason) => {
    const view = concernView(item);
    const [first, second] = view.review_history.rounds;
    let confirmation_note: string | undefined = 'Attention explanation.';
    let expected = confirmed.note;
    switch (reason) {
      case 'no note':
        view.open[1].resolutions = [older, { ...confirmed, note: undefined }];
        confirmation_note = undefined;
        expected = 'A later review did, without explaining why.';
        break;
      case 'attention only':
        view.open[1].resolutions = [];
        expected = confirmation_note;
        break;
      case 'blank gate note':
        view.open[1].resolutions = [{ ...confirmed, note: '  ' }];
        expected = confirmation_note;
        break;
      case 'missing verdict':
        first.verdicts.pop();
        break;
      case 'ambiguous verdict':
        second.verdicts[0].sequence = 29;
        break;
      case 'unmatched collision':
        view.review_history.unmatched_verdicts[0].sequence = 29;
        break;
      case 'unknown head':
        delete first.verdicts[1].head_sha;
        first.reviewed_head.status = 'head_unknown';
        break;
      case 'plan confirmation':
        view.open[1].stage_kind = 'plan';
        break;
      case 'check confirmation':
        break;
    }
    open(
      {
        ...item,
        context: {
          ...item.context,
          confirmation_note,
          provenance: reason === 'check confirmation' ? 'server_check' : undefined,
        },
      },
      { view },
    );
    await screen.findByText('Not checked');
    const fixed = fact("Says it's fixed");
    expect(fixed).toHaveTextContent(expected);
    expect(fixed).toHaveTextContent('The version is unknown.');
    expect(fixed).not.toHaveTextContent(
      /confirmed-head|unrelated-head|wip|extra|Older confirmation/,
    );
    expect(fact("Says it isn't")).toHaveTextContent('The cursor repeats.');
  });
});
