import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { gateFixtures } from '../test-api';
import {
  api,
  ApiClientError,
  CSRF_COOKIE_NAME,
  CSRF_HEADER_NAME,
  isEscalationReference,
} from './client';

/*
 * The api.* wrappers are thin, but the CSRF auto-attach is the kind
 * of behaviour you only notice when it stops working. Lock it in.
 */

function setCookie(name: string, value: string) {
  // jsdom enforces the __Host- prefix's "must have Secure" rule, so
  // include Secure here even though tests run over http://localhost.
  // Path=/ + no Domain are also __Host- requirements.
  document.cookie = `${name}=${value}; path=/; Secure`;
}

function clearCookie(name: string) {
  document.cookie = `${name}=; path=/; Secure; expires=Thu, 01 Jan 1970 00:00:00 GMT`;
}

function mockFetch(): ReturnType<typeof vi.fn> {
  const fetchMock = vi.fn(
    async () =>
      new Response('{"items":[],"next_cursor":null}', {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      }),
  );
  vi.stubGlobal('fetch', fetchMock);
  return fetchMock;
}

function lastInit(fetchMock: ReturnType<typeof vi.fn>): RequestInit {
  const last = fetchMock.mock.calls[fetchMock.mock.calls.length - 1];
  return (last[1] as RequestInit) ?? {};
}

function headerOf(init: RequestInit, name: string): string | undefined {
  const headers = init.headers as Record<string, string> | undefined;
  if (!headers) return undefined;
  // Case-insensitive lookup — the wrapper always emits canonical
  // casing, so a direct lookup is enough.
  return headers[name];
}

describe('api request CSRF auto-attach', () => {
  beforeEach(() => {
    clearCookie(CSRF_COOKIE_NAME);
    vi.unstubAllGlobals();
  });
  afterEach(() => {
    clearCookie(CSRF_COOKIE_NAME);
    vi.unstubAllGlobals();
  });

  it('omits the CSRF header from a GET even when the cookie is present', async () => {
    setCookie(CSRF_COOKIE_NAME, 'tok123');
    const fetchMock = mockFetch();

    await api.listRuns();

    const init = lastInit(fetchMock);
    expect(init.method ?? 'GET').toBe('GET');
    expect(headerOf(init, CSRF_HEADER_NAME)).toBeUndefined();
  });

  it('attaches the CSRF header from the cookie on POST', async () => {
    setCookie(CSRF_COOKIE_NAME, 'tok-post');
    const fetchMock = mockFetch();

    await api.submitApproval('stage-id', { decision: 'approve' });

    const init = lastInit(fetchMock);
    expect(init.method).toBe('POST');
    expect(headerOf(init, CSRF_HEADER_NAME)).toBe('tok-post');
  });

  it('omits the CSRF header on POST when no cookie is set (bearer-token caller)', async () => {
    const fetchMock = mockFetch();

    await api.submitApproval('stage-id', { decision: 'approve' });

    const init = lastInit(fetchMock);
    expect(init.method).toBe('POST');
    expect(headerOf(init, CSRF_HEADER_NAME)).toBeUndefined();
  });

  it('forwards credentials: include so the session + CSRF cookies ride along', async () => {
    setCookie(CSRF_COOKIE_NAME, 'tok-creds');
    const fetchMock = mockFetch();

    await api.submitApproval('stage-id', { decision: 'approve' });

    const init = lastInit(fetchMock);
    expect(init.credentials).toBe('include');
  });
});

describe('api.listGlobalAudit', () => {
  beforeEach(() => vi.unstubAllGlobals());
  afterEach(() => vi.unstubAllGlobals());

  it('hits /v0/audit with no query string when no params are passed', async () => {
    const fetchMock = mockFetch();
    await api.listGlobalAudit();
    const url = fetchMock.mock.calls.at(-1)?.[0] as string;
    expect(url).toMatch(/\/v0\/audit$/);
  });

  it('serialises every filter into the query string (snake_case for run_id)', async () => {
    const fetchMock = mockFetch();
    await api.listGlobalAudit({
      limit: 20,
      cursor: 'abc',
      category: 'plan_generated',
      runId: '11111111-2222-3333-4444-555555555555',
    });
    const url = fetchMock.mock.calls.at(-1)?.[0] as string;
    expect(url).toContain('limit=20');
    expect(url).toContain('cursor=abc');
    expect(url).toContain('category=plan_generated');
    expect(url).toContain('run_id=11111111-2222-3333-4444-555555555555');
  });

  it('omits empty / undefined params from the query string', async () => {
    const fetchMock = mockFetch();
    await api.listGlobalAudit({ limit: 100 });
    const url = fetchMock.mock.calls.at(-1)?.[0] as string;
    expect(url).toContain('limit=100');
    expect(url).not.toContain('cursor=');
    expect(url).not.toContain('category=');
    expect(url).not.toContain('run_id=');
  });
});

describe('api.listRunAudit stage_id filter (#215)', () => {
  beforeEach(() => vi.unstubAllGlobals());
  afterEach(() => vi.unstubAllGlobals());

  it('serialises stageId as the snake_case `stage_id` query param', async () => {
    const fetchMock = mockFetch();
    await api.listRunAudit('11111111-2222-3333-4444-555555555555', {
      stageId: '99999999-9999-9999-9999-999999999999',
    });
    const url = fetchMock.mock.calls.at(-1)?.[0] as string;
    expect(url).toContain('stage_id=99999999-9999-9999-9999-999999999999');
  });

  it('omits stage_id from the query string when not provided', async () => {
    const fetchMock = mockFetch();
    await api.listRunAudit('11111111-2222-3333-4444-555555555555');
    const url = fetchMock.mock.calls.at(-1)?.[0] as string;
    expect(url).not.toContain('stage_id=');
  });
});

describe('api.getStagePromptRender (#215)', () => {
  beforeEach(() => vi.unstubAllGlobals());
  afterEach(() => vi.unstubAllGlobals());

  it('hits /v0/stages/{id}/prompt-render with no body or signature header', async () => {
    const fetchMock = mockFetch();
    await api.getStagePromptRender('11111111-2222-3333-4444-555555555555');
    const url = fetchMock.mock.calls.at(-1)?.[0] as string;
    expect(url).toMatch(/\/v0\/stages\/[^/]+\/prompt-render$/);

    const init = lastInit(fetchMock);
    expect((init.method ?? 'GET').toUpperCase()).toBe('GET');
    expect(headerOf(init, 'X-Fishhawk-Signature')).toBeUndefined();
  });
});

describe('api.listCampaigns (ADR-047 / #1437)', () => {
  beforeEach(() => vi.unstubAllGlobals());
  afterEach(() => vi.unstubAllGlobals());

  it('hits /v0/campaigns with a GET and no query string when no params are passed', async () => {
    const fetchMock = mockFetch();
    await api.listCampaigns();
    const url = fetchMock.mock.calls.at(-1)?.[0] as string;
    expect(url).toMatch(/\/v0\/campaigns$/);
    const init = lastInit(fetchMock);
    expect((init.method ?? 'GET').toUpperCase()).toBe('GET');
  });

  it('serialises every filter into the query string', async () => {
    const fetchMock = mockFetch();
    await api.listCampaigns({
      limit: 25,
      cursor: 'abc',
      repo: 'kuhlman-labs/fishhawk',
      state: 'running',
    });
    const url = fetchMock.mock.calls.at(-1)?.[0] as string;
    expect(url).toContain('limit=25');
    expect(url).toContain('cursor=abc');
    expect(url).toContain('repo=kuhlman-labs%2Ffishhawk');
    expect(url).toContain('state=running');
  });

  it('omits empty / undefined params from the query string', async () => {
    const fetchMock = mockFetch();
    await api.listCampaigns({ limit: 50 });
    const url = fetchMock.mock.calls.at(-1)?.[0] as string;
    expect(url).toContain('limit=50');
    expect(url).not.toContain('cursor=');
    expect(url).not.toContain('repo=');
    expect(url).not.toContain('state=');
  });
});

describe('api.getCampaignStatus (ADR-047 / #1437)', () => {
  beforeEach(() => vi.unstubAllGlobals());
  afterEach(() => vi.unstubAllGlobals());

  it('hits /v0/campaigns/{id}/status with a GET and url-encodes the id', async () => {
    const fetchMock = mockFetch();
    await api.getCampaignStatus('cccccccc-1111-1111-1111-111111111111');
    const url = fetchMock.mock.calls.at(-1)?.[0] as string;
    expect(url).toBe('/v0/campaigns/cccccccc-1111-1111-1111-111111111111/status');
    const init = lastInit(fetchMock);
    expect((init.method ?? 'GET').toUpperCase()).toBe('GET');
  });
});

describe('api.listAttention (E40.1 / #1713)', () => {
  beforeEach(() => vi.unstubAllGlobals());
  afterEach(() => vi.unstubAllGlobals());

  it('hits /v0/attention with a GET and no query string when no params are passed', async () => {
    const fetchMock = mockFetch();
    await api.listAttention();
    expect(fetchMock.mock.calls[0][0]).toBe('/v0/attention');
    const init = lastInit(fetchMock);
    expect(init.method ?? 'GET').toBe('GET');
    expect(headerOf(init, CSRF_HEADER_NAME)).toBeUndefined();
  });

  it('serialises limit into the query string', async () => {
    const fetchMock = mockFetch();
    await api.listAttention({ limit: 25 });
    expect(fetchMock.mock.calls[0][0]).toBe('/v0/attention?limit=25');
  });

  it('omits an unset limit from the query string', async () => {
    const fetchMock = mockFetch();
    await api.listAttention({});
    expect(fetchMock.mock.calls[0][0]).toBe('/v0/attention');
  });
});

describe('api decision write surfaces (E40.2 / #1717)', () => {
  beforeEach(() => {
    clearCookie(CSRF_COOKIE_NAME);
    vi.unstubAllGlobals();
  });
  afterEach(() => {
    clearCookie(CSRF_COOKIE_NAME);
    vi.unstubAllGlobals();
  });

  function okFetch(body: unknown = {}): ReturnType<typeof vi.fn> {
    const fetchMock = vi.fn(
      async () =>
        new Response(JSON.stringify(body), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        }),
    );
    vi.stubGlobal('fetch', fetchMock);
    return fetchMock;
  }

  it('decideScopeAmendment POSTs the decision to the run+amendment URL with CSRF', async () => {
    setCookie(CSRF_COOKIE_NAME, 'tok-amend');
    const fetchMock = okFetch();
    await api.decideScopeAmendment('run-1', 'amend-9', { decision: 'approve', reason: 'ok' });
    expect(fetchMock.mock.calls[0][0]).toBe('/v0/runs/run-1/scope-amendments/amend-9/decision');
    const init = lastInit(fetchMock);
    expect(init.method).toBe('POST');
    expect(headerOf(init, CSRF_HEADER_NAME)).toBe('tok-amend');
    expect(JSON.parse(String(init.body))).toEqual({ decision: 'approve', reason: 'ok' });
  });

  it('decideScopeAmendment url-encodes both path segments', async () => {
    const fetchMock = okFetch();
    await api.decideScopeAmendment('run/1', 'amend 9', { decision: 'deny' });
    expect(fetchMock.mock.calls[0][0]).toBe('/v0/runs/run%2F1/scope-amendments/amend%209/decision');
  });

  it('waiveConcern POSTs the reason and judgement to the concern waive URL', async () => {
    const fetchMock = okFetch();
    await api.waiveConcern('concern-3', {
      reason: 'accepted trade-off',
      judgement: 'tradeoff',
      tradeoff_cost: 'one extra round trip',
    });
    expect(fetchMock.mock.calls[0][0]).toBe('/v0/concerns/concern-3/waive');
    const init = lastInit(fetchMock);
    expect(init.method).toBe('POST');
    expect(JSON.parse(String(init.body))).toEqual({
      reason: 'accepted trade-off',
      judgement: 'tradeoff',
      tradeoff_cost: 'one extra round trip',
    });
  });

  it('deferConcern POSTs parent_epic and judgement to the concern defer URL', async () => {
    const fetchMock = okFetch();
    await api.deferConcern('concern-4', {
      judgement: 'defect_pre_existing',
      parent_epic: '#12',
      note: 'later',
    });
    expect(fetchMock.mock.calls[0][0]).toBe('/v0/concerns/concern-4/defer');
    const init = lastInit(fetchMock);
    expect(init.method).toBe('POST');
    expect(JSON.parse(String(init.body))).toEqual({
      judgement: 'defect_pre_existing',
      parent_epic: '#12',
      note: 'later',
    });
  });

  it('arbitrateAcceptance POSTs reason + acknowledge to the run URL', async () => {
    const fetchMock = okFetch();
    await api.arbitrateAcceptance('run-2', {
      reason: 'shipping anyway',
      acknowledge_failed_criteria: true,
    });
    expect(fetchMock.mock.calls[0][0]).toBe('/v0/runs/run-2/acceptance-arbitration');
    const init = lastInit(fetchMock);
    expect(init.method).toBe('POST');
    expect(JSON.parse(String(init.body))).toEqual({
      reason: 'shipping anyway',
      acknowledge_failed_criteria: true,
    });
  });

  it('throws ApiClientError carrying the parsed error code on a non-2xx', async () => {
    const fetchMock = vi.fn(
      async () =>
        new Response(JSON.stringify({ error: 'amendment_already_decided' }), {
          status: 409,
          headers: { 'Content-Type': 'application/json' },
        }),
    );
    vi.stubGlobal('fetch', fetchMock);
    const err = await api
      .decideScopeAmendment('run-1', 'amend-9', { decision: 'approve' })
      .then(() => null)
      .catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiClientError);
    expect((err as ApiClientError).status).toBe(409);
    expect((err as ApiClientError).body?.error).toBe('amendment_already_decided');
  });
});

describe('api.listStageChecks (#228)', () => {
  beforeEach(() => vi.unstubAllGlobals());
  afterEach(() => vi.unstubAllGlobals());

  it('hits /v0/stages/{id}/checks with no body or body content', async () => {
    const fetchMock = mockFetch();
    await api.listStageChecks('11111111-2222-3333-4444-555555555555');
    const url = fetchMock.mock.calls.at(-1)?.[0] as string;
    expect(url).toMatch(/\/v0\/stages\/[^/]+\/checks$/);

    const init = lastInit(fetchMock);
    expect((init.method ?? 'GET').toUpperCase()).toBe('GET');
  });
});

describe('api.listRunAudit since_sequence anchor (#1715)', () => {
  beforeEach(() => vi.unstubAllGlobals());
  afterEach(() => vi.unstubAllGlobals());

  it('serialises sinceSequence as since_sequence alongside limit', async () => {
    const fetchMock = mockFetch();
    await api.listRunAudit('11111111-2222-3333-4444-555555555555', {
      sinceSequence: 41,
      limit: 1,
    });
    const url = fetchMock.mock.calls.at(-1)?.[0] as string;
    expect(url).toBe(
      '/v0/runs/11111111-2222-3333-4444-555555555555/audit?limit=1&since_sequence=41',
    );
  });

  it('keeps a zero anchor (entry 1 resolves via since_sequence=0)', async () => {
    const fetchMock = mockFetch();
    await api.listRunAudit('11111111-2222-3333-4444-555555555555', {
      sinceSequence: 0,
      limit: 1,
    });
    const url = fetchMock.mock.calls.at(-1)?.[0] as string;
    expect(url).toContain('since_sequence=0');
  });

  it('omits since_sequence when not provided', async () => {
    const fetchMock = mockFetch();
    await api.listRunAudit('11111111-2222-3333-4444-555555555555', { limit: 5 });
    const url = fetchMock.mock.calls.at(-1)?.[0] as string;
    expect(url).not.toContain('since_sequence');
  });
});

describe('api.getRunGateView (#1715)', () => {
  beforeEach(() => vi.unstubAllGlobals());
  afterEach(() => vi.unstubAllGlobals());

  it('reads optional gate facts', async () => {
    const reply = {
      run_id: 'run',
      history_incomplete: false,
      ...gateFixtures.concerns,
      ...gateFixtures.checks,
      ...gateFixtures.cut,
    };
    mockFetch().mockResolvedValueOnce(new Response(JSON.stringify(reply)));
    const view = await api.getRunGateView('run');
    expect(view).toStrictEqual({ ...reply, suppressed_relitigations: [] });
    expect(view.open[0].severity_clamped_from).toBe('high');
    expect(view.open[0].quote_unverified).toBe(true);
    expect(view.open[0].fixups?.[0].outcome).toBe('superseded');
    expect(view.open[0].resolutions?.[0].sequence).toBe(29);
    expect(view.settled[0].severity_clamped_from).toBe('medium');
    expect(view.settled[0].quote_unverified).toBe(true);
    expect(view.live_validation?.pending_criteria_count).toBe(2);
    expect(view.gate_isolation?.worst_class).toBe('container');
    expect(view.diff_secrets_suppressed?.suppressed_hit_count).toBe(3);
  });

  it('reads the recorded gate view and legacy responses', async () => {
    const fetchMock = mockFetch();
    const read = (body: string) => {
      fetchMock.mockResolvedValueOnce(
        new Response(body, { headers: { 'Content-Type': 'application/json' } }),
      );
      return api.getRunGateView('00000000-0000-4000-8000-000000000001');
    };
    const raw = readFileSync(resolve(__dirname, '../../../testdata/wire/gate_view.json'), 'utf8');
    const view = await read(raw);
    expect(view).toStrictEqual(JSON.parse(raw));
    expect(view.suppressed_relitigations[0].settled_ref).toBe('concern-abc');
    expect(view.review_head_mismatch?.review_round_sequence).toBe(20);
    const history = view.review_history;
    expect(history?.rounds_status).toBe('ok');
    expect(history?.verdicts_status).toBe('ok');
    expect(history?.commits_status).toBe('ok');
    expect(history?.children_status).toBe('ok');
    expect(history?.has_children).toBe(false);
    expect(history?.unavailable_sources).toEqual([]);
    const round = history?.rounds?.[0];
    expect(round?.sequence).toBe(10);
    expect(round?.reviewed_head.sha).toBe('wip');
    expect(round?.reviewed_head.full_file_count).toBe(2);
    expect(round?.reviewed_head.partial_files).toEqual(['partial.go']);
    expect(round?.reviewed_head.omitted_files).toEqual(['omitted.go']);
    expect(round?.verdicts?.[1].review_round_sequence).toBe(10);
    expect(round?.verdicts?.[1].reviewer_model).toBe('second');
    expect(history?.unmatched_verdicts?.[0].head_sha).toBe('extra');
    expect(history?.post_review_commits?.[0].records).toEqual([
      { category: 'pull_request_opened', sequence: 23 },
      { category: 'operator_commit_vouched', sequence: 24 },
    ]);
    const unavailable = {
      rounds_status: 'unavailable',
      verdicts_status: 'ok',
      commits_status: 'unavailable',
      children_status: 'unavailable',
      unavailable_sources: ['implement_review_started', 'decomposed_children'],
      unmatched_verdicts: [],
    };
    const partial = await read(JSON.stringify({ ...view, review_history: unavailable }));
    expect(partial.review_history).toStrictEqual(unavailable);
    const legacy = { run_id: view.run_id, open: [], settled: [], history_incomplete: false };
    expect(await read(JSON.stringify(legacy))).toStrictEqual({
      ...legacy,
      suppressed_relitigations: [],
    });
    expect(
      await read(
        JSON.stringify({ ...legacy, suppressed_relitigations: null, review_history: null }),
      ),
    ).toStrictEqual({
      ...legacy,
      suppressed_relitigations: [],
      review_history: null,
    });
  });

  it('hits /v0/runs/{id}/gate-view with a GET and no query string by default', async () => {
    const fetchMock = mockFetch();
    await api.getRunGateView('11111111-2222-3333-4444-555555555555');
    expect(fetchMock.mock.calls[0][0]).toBe(
      '/v0/runs/11111111-2222-3333-4444-555555555555/gate-view',
    );
    const init = lastInit(fetchMock);
    expect(init.method ?? 'GET').toBe('GET');
  });

  it('serialises stageKind as the snake_case stage_kind query param', async () => {
    const fetchMock = mockFetch();
    await api.getRunGateView('11111111-2222-3333-4444-555555555555', { stageKind: 'implement' });
    expect(fetchMock.mock.calls[0][0]).toBe(
      '/v0/runs/11111111-2222-3333-4444-555555555555/gate-view?stage_kind=implement',
    );
  });

  it('url-encodes the run id path segment', async () => {
    const fetchMock = mockFetch();
    await api.getRunGateView('a/b');
    expect(fetchMock.mock.calls[0][0]).toBe('/v0/runs/a%2Fb/gate-view');
  });

  it('surfaces a 503 gate_view_unconfigured as an ApiClientError with the parsed envelope', async () => {
    const envelope = {
      error: 'gate_view_unconfigured',
      message: 'concern repository is not configured',
    };
    vi.stubGlobal(
      'fetch',
      vi.fn(
        async () =>
          new Response(JSON.stringify(envelope), {
            status: 503,
            headers: { 'Content-Type': 'application/json' },
          }),
      ),
    );
    const err = await api.getRunGateView('11111111-2222-3333-4444-555555555555').catch((e) => e);
    expect(err).toBeInstanceOf(ApiClientError);
    expect((err as ApiClientError).status).toBe(503);
    expect((err as ApiClientError).body).toEqual(envelope);
    expect((err as ApiClientError).message).toBe('concern repository is not configured');
  });
});

describe('repo dashboard rollups (E40.3 / #1714)', () => {
  beforeEach(() => vi.unstubAllGlobals());
  afterEach(() => vi.unstubAllGlobals());

  it('builds each rollup path with owner and name encoded separately and no default weeks', async () => {
    const fetchMock = mockFetch();
    await api.getRepoThroughput('acme', 'app');
    await api.getRepoHealth('acme', 'app');
    await api.getRepoEconomics('acme', 'app');
    await api.getRepoPosture('acme', 'app');
    expect(fetchMock.mock.calls.map((c) => c[0])).toEqual([
      '/v0/repos/acme/app/throughput',
      '/v0/repos/acme/app/health',
      '/v0/repos/acme/app/economics',
      '/v0/repos/acme/app/posture',
    ]);
    for (const call of fetchMock.mock.calls) {
      const init = (call[1] as RequestInit) ?? {};
      expect((init.method ?? 'GET').toUpperCase()).toBe('GET');
    }
  });

  it('passes weeks only when the caller sets it', async () => {
    const fetchMock = mockFetch();
    await api.getRepoThroughput('acme', 'app', { weeks: 4 });
    await api.getRepoHealth('acme', 'app', { weeks: 52 });
    await api.getRepoEconomics('acme', 'app', { weeks: 1 });
    await api.getRepoThroughput('acme', 'app', {});
    expect(fetchMock.mock.calls.map((c) => c[0])).toEqual([
      '/v0/repos/acme/app/throughput?weeks=4',
      '/v0/repos/acme/app/health?weeks=52',
      '/v0/repos/acme/app/economics?weeks=1',
      '/v0/repos/acme/app/throughput',
    ]);
  });

  it('encodes a separator inside owner or name rather than splitting the path', async () => {
    const fetchMock = mockFetch();
    await api.getRepoHealth('a/b', 'c d?');
    expect(fetchMock.mock.calls[0][0]).toBe('/v0/repos/a%2Fb/c%20d%3F/health');
  });
});

/*
 * Compliance-export reads (E40.6 / #1718). These two bypass `request`
 * because partiality and continuation ride RESPONSE HEADERS, so the
 * header parsing and the error-envelope path are worth pinning directly.
 */
describe('api.getAuditExportPage', () => {
  afterEach(() => vi.unstubAllGlobals());

  function stub(status: number, body: string, headers: Record<string, string> = {}) {
    const fetchMock = vi.fn(
      async () =>
        new Response(body, { status, headers: { 'Content-Type': 'application/json', ...headers } }),
    );
    vi.stubGlobal('fetch', fetchMock);
    return fetchMock;
  }

  const OK_BODY = '{"schema":"v1","exported_at":"2026-09-20T12:00:00Z","runs":{}}';

  it('encodes repo once and carries limit', async () => {
    const fetchMock = stub(200, OK_BODY, { 'X-Fishhawk-Export-Complete': 'true' });
    await api.getAuditExportPage({ repo: 'acme/app', limit: 25 });
    expect(String(fetchMock.mock.calls[0][0])).toBe('/v0/audit/export?repo=acme%2Fapp&limit=25');
    expect(headerOf(lastInit(fetchMock), 'Accept')).toBe('application/json');
  });

  it('omits limit when the caller does not set one', async () => {
    const fetchMock = stub(200, OK_BODY, { 'X-Fishhawk-Export-Complete': 'true' });
    await api.getAuditExportPage({ repo: 'acme/app' });
    expect(String(fetchMock.mock.calls[0][0])).toBe('/v0/audit/export?repo=acme%2Fapp');
  });

  it("reads complete only from the EXACT string 'true', and the next cursor", async () => {
    stub(200, OK_BODY, {
      'X-Fishhawk-Export-Complete': 'true',
      'X-Fishhawk-Export-Next-Cursor': 'cur-1',
    });
    const page = await api.getAuditExportPage({ repo: 'acme/app' });
    expect(page.complete).toBe(true);
    expect(page.nextCursor).toBe('cur-1');
    expect(page.data.schema).toBe('v1');
  });

  it("treats the literal 'false' as not complete", async () => {
    stub(200, OK_BODY, { 'X-Fishhawk-Export-Complete': 'false' });
    expect((await api.getAuditExportPage({ repo: 'acme/app' })).complete).toBe(false);
  });

  it('treats a MISSING complete header as not complete, and a missing cursor as null', async () => {
    stub(200, OK_BODY);
    const page = await api.getAuditExportPage({ repo: 'acme/app' });
    expect(page.complete).toBe(false);
    expect(page.nextCursor).toBeNull();
  });

  it('throws ApiClientError carrying status 403 and the parsed details', async () => {
    stub(
      403,
      '{"error":"insufficient_scope","message":"token is missing required scope: read:audit-export","details":{"required_scope":"read:audit-export"}}',
    );
    const err = await api.getAuditExportPage({ repo: 'acme/app' }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiClientError);
    const api_err = err as ApiClientError;
    expect(api_err.status).toBe(403);
    expect(api_err.body?.details?.required_scope).toBe('read:audit-export');
    expect(api_err.message).toContain('read:audit-export');
  });

  it('falls back to a status message when the error body is not JSON', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response('bad gateway', { status: 502 })),
    );
    const err = (await api
      .getAuditExportPage({ repo: 'acme/app' })
      .catch((e: unknown) => e)) as ApiClientError;
    expect(err.status).toBe(502);
    expect(err.message).toBe('request failed: 502');
  });
});

describe('api.getAuditExportDownload', () => {
  afterEach(() => vi.unstubAllGlobals());

  it('returns the raw Response so the caller can read body and headers', async () => {
    const fetchMock = vi.fn(
      async () =>
        new Response('{"schema":"v1","exported_at":"2026-09-20T12:00:00Z","runs":{}}', {
          status: 200,
          headers: {
            'Content-Type': 'application/json',
            'Content-Disposition': 'attachment; filename="export.json"',
          },
        }),
    );
    vi.stubGlobal('fetch', fetchMock);
    const res = await api.getAuditExportDownload({ repo: 'acme/app' });
    expect(String(fetchMock.mock.calls[0][0])).toBe('/v0/audit/export?repo=acme%2Fapp');
    expect(res.headers.get('Content-Disposition')).toBe('attachment; filename="export.json"');
    expect(await res.text()).toContain('"schema":"v1"');
  });

  it('throws ApiClientError on a non-2xx', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(
        async () =>
          new Response('{"error":"audit_unavailable","message":"audit store down"}', {
            status: 503,
            headers: { 'Content-Type': 'application/json' },
          }),
      ),
    );
    const err = (await api
      .getAuditExportDownload({ repo: 'acme/app' })
      .catch((e: unknown) => e)) as ApiClientError;
    expect(err).toBeInstanceOf(ApiClientError);
    expect(err.status).toBe(503);
    expect(err.message).toBe('audit store down');
  });
});

describe('error envelope', () => {
  afterEach(() => vi.unstubAllGlobals());

  it('reads the nested envelope the server sends', async () => {
    const body =
      '{"error":{"code":"stage_not_parked","message":"Too late.","details":{"stage":"s"}}}';
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response(body, { status: 409 })),
    );
    const err = (await api.getRun('r').catch((e: unknown) => e)) as ApiClientError;
    expect(err.message).toBe('Too late.');
    expect(err.body).toEqual({
      error: 'stage_not_parked',
      message: 'Too late.',
      details: { stage: 's' },
    });
  });
});

describe('change of command on the bridge (E76.6 / #3769)', () => {
  beforeEach(() => vi.unstubAllGlobals());
  afterEach(() => vi.unstubAllGlobals());

  function lastURL(fetchMock: ReturnType<typeof vi.fn>): string {
    return fetchMock.mock.calls.at(-1)?.[0] as string;
  }

  function lastBody(fetchMock: ReturnType<typeof vi.fn>): Record<string, unknown> {
    return JSON.parse(String(lastInit(fetchMock).body)) as Record<string, unknown>;
  }

  it('getCaptain GETs /v0/captain with repo encoded once as a query param', async () => {
    const fetchMock = mockFetch();
    await api.getCaptain('acme/app');
    expect(lastURL(fetchMock)).toBe('/v0/captain?repo=acme%2Fapp');
    expect(lastInit(fetchMock).method ?? 'GET').toBe('GET');
    expect(lastInit(fetchMock).body).toBeUndefined();
  });

  it('captainOffer POSTs repo + successor as JSON', async () => {
    const fetchMock = mockFetch();
    await api.captainOffer({ repo: 'acme/app', successor: 'github:bob' });
    const init = lastInit(fetchMock);
    expect(lastURL(fetchMock)).toBe('/v0/captain/offer');
    expect(init.method).toBe('POST');
    expect(headerOf(init, 'Content-Type')).toBe('application/json');
    expect(lastBody(fetchMock)).toEqual({ repo: 'acme/app', successor: 'github:bob' });
  });

  it.each([
    ['withdraw', (r: string) => api.captainWithdraw(r)],
    ['accept', (r: string) => api.captainAccept(r)],
    ['relinquish', (r: string) => api.captainRelinquish(r)],
    ['claim', (r: string) => api.captainClaim(r)],
  ] as const)(
    'captain %s POSTs EXACTLY {repo} — never successor, never delegated',
    async (verb, call) => {
      const fetchMock = mockFetch();
      await call('acme/app');
      const init = lastInit(fetchMock);
      expect(lastURL(fetchMock)).toBe(`/v0/captain/${verb}`);
      expect(init.method).toBe('POST');
      expect(headerOf(init, 'Content-Type')).toBe('application/json');
      const body = lastBody(fetchMock);
      expect(body).toEqual({ repo: 'acme/app' });
      expect(body).not.toHaveProperty('successor');
      expect(body).not.toHaveProperty('delegated');
    },
  );

  it('captainOffer never sends delegated', async () => {
    const fetchMock = mockFetch();
    await api.captainOffer({ repo: 'acme/app', successor: 'github:bob' });
    expect(lastBody(fetchMock)).not.toHaveProperty('delegated');
  });

  it('getHandoverBrief carries repo and omits every unset selector', async () => {
    const fetchMock = mockFetch();
    await api.getHandoverBrief({ repo: 'acme/app' });
    expect(lastURL(fetchMock)).toBe('/v0/handover-brief?repo=acme%2Fapp');
  });

  it('getHandoverBrief serialises section + both sequences, keeping an explicit 0', async () => {
    const fetchMock = mockFetch();
    await api.getHandoverBrief({
      repo: 'acme/app',
      section: 'in_flight',
      fromSequence: 0,
      toSequence: 42,
    });
    const url = new URL(lastURL(fetchMock), 'http://localhost');
    expect(url.pathname).toBe('/v0/handover-brief');
    expect(url.searchParams.get('repo')).toBe('acme/app');
    expect(url.searchParams.get('section')).toBe('in_flight');
    expect(url.searchParams.get('from_sequence')).toBe('0');
    expect(url.searchParams.get('to_sequence')).toBe('42');
  });

  it('getRepoDelegation encodes owner and name separately and omits unset params', async () => {
    const fetchMock = mockFetch();
    await api.getRepoDelegation('ac/me', 'ap/p');
    expect(lastURL(fetchMock)).toBe('/v0/repos/ac%2Fme/ap%2Fp/delegation');
    expect(lastInit(fetchMock).method ?? 'GET').toBe('GET');
  });

  it('getRepoDelegation serialises source, ref and workflow when set', async () => {
    const fetchMock = mockFetch();
    await api.getRepoDelegation('acme', 'app', {
      source: 'run_cache',
      ref: 'feat/x',
      workflow: 'feature_change',
    });
    const url = new URL(lastURL(fetchMock), 'http://localhost');
    expect(url.pathname).toBe('/v0/repos/acme/app/delegation');
    expect(url.searchParams.get('source')).toBe('run_cache');
    expect(url.searchParams.get('ref')).toBe('feat/x');
    expect(url.searchParams.get('workflow')).toBe('feature_change');
  });

  it('getRepoDelegationConfirmation hits /delegation/confirmation with separate encoding', async () => {
    const fetchMock = mockFetch();
    await api.getRepoDelegationConfirmation('ac/me', 'ap/p');
    expect(lastURL(fetchMock)).toBe('/v0/repos/ac%2Fme/ap%2Fp/delegation/confirmation');
    await api.getRepoDelegationConfirmation('acme', 'app', { source: 'ref', ref: 'main' });
    expect(lastURL(fetchMock)).toBe(
      '/v0/repos/acme/app/delegation/confirmation?source=ref&ref=main',
    );
  });

  it('confirmRepoDelegation POSTs the exact confirm body and never delegated', async () => {
    const fetchMock = mockFetch();
    await api.confirmRepoDelegation('ac/me', 'ap/p', {
      workflow: 'feature_change',
      content_hash: 'c'.repeat(64),
      source: 'ref',
    });
    const init = lastInit(fetchMock);
    expect(lastURL(fetchMock)).toBe('/v0/repos/ac%2Fme/ap%2Fp/delegation/confirm');
    expect(init.method).toBe('POST');
    expect(headerOf(init, 'Content-Type')).toBe('application/json');
    expect(lastBody(fetchMock)).toEqual({
      workflow: 'feature_change',
      content_hash: 'c'.repeat(64),
      source: 'ref',
    });
    expect(lastBody(fetchMock)).not.toHaveProperty('delegated');
  });

  it('lowerRepoDelegation POSTs the exact lower body and never delegated', async () => {
    const fetchMock = mockFetch();
    await api.lowerRepoDelegation('acme', 'app', {
      workflow: 'feature_change',
      proposed_tier: 'low',
      proposed_escalation: { paths: ['backend/**'], max_autonomy: 'low' },
      reason: 'new captain',
      labels: ['area:backend'],
    });
    const init = lastInit(fetchMock);
    expect(lastURL(fetchMock)).toBe('/v0/repos/acme/app/delegation/lower');
    expect(init.method).toBe('POST');
    expect(headerOf(init, 'Content-Type')).toBe('application/json');
    expect(lastBody(fetchMock)).toEqual({
      workflow: 'feature_change',
      proposed_tier: 'low',
      proposed_escalation: { paths: ['backend/**'], max_autonomy: 'low' },
      reason: 'new captain',
      labels: ['area:backend'],
    });
    expect(lastBody(fetchMock)).not.toHaveProperty('delegated');
  });

  it('attaches the CSRF header to a captain verb', async () => {
    setCookie(CSRF_COOKIE_NAME, 'tok-captain');
    const fetchMock = mockFetch();
    await api.captainClaim('acme/app');
    expect(headerOf(lastInit(fetchMock), CSRF_HEADER_NAME)).toBe('tok-captain');
    clearCookie(CSRF_COOKIE_NAME);
  });
});

it('recognizes only a crew reference', () => {
  const ref = {
    sent_sequence: 42,
    sender_role: 'planner',
    age_seconds: 0,
    anchor: { issue_ref: 'a/b#7' },
  };
  for (const anchor of [ref.anchor, { repository: 'a/b' }, { run_id: 'run' }]) {
    expect(isEscalationReference({ ...ref, anchor })).toBe(true);
  }
  for (const key of Object.keys(ref)) {
    const rest = Object.fromEntries(Object.entries(ref).filter(([name]) => name !== key));
    expect(isEscalationReference(rest), key).toBe(false);
  }
  for (const bad of [
    null,
    42,
    [],
    'message',
    { ...ref, summary: 'secret' },
    { ...ref, kind: 'decision' },
    { ...ref, request: {} },
    ...[0, -1, 1.2, 2 ** 53, '42'].map((sent_sequence) => ({ ...ref, sent_sequence })),
    ...[-1, 1.2, 2 ** 53, '0'].map((age_seconds) => ({ ...ref, age_seconds })),
    ...['  ', null, 123].map((sender_role) => ({ ...ref, sender_role })),
    ...[
      null,
      'repo',
      {},
      { decision_record_id: 'x' },
      { run_id: '  ' },
      { repository: 7 },
      { issue_ref: '' },
      { run_id: 'run', repository: 'a/b' },
      { ...ref.anchor, extra: '' },
    ].map((anchor) => ({ ...ref, anchor })),
  ]) {
    expect(isEscalationReference(bad), JSON.stringify(bad)).toBe(false);
  }
});

describe('session answer and dismiss headers', () => {
  afterEach(() => {
    clearCookie('__Host-csrf');
    vi.unstubAllGlobals();
  });

  it.each(['answer', 'dismiss'])('sends a qualified %s POST', async (verb) => {
    setCookie('__Host-csrf', 'known-session-token');
    const spy = mockFetch();
    if (verb === 'answer') await api.answerCaptainRequest('org/team/repo', 'D7', { choice: 'A' });
    else
      await api.dismissCaptainRequest('org/team/repo', 'D7', { reason: 'moot', note: 'Resolved' });

    expect(spy).toHaveBeenCalledTimes(1);
    expect(spy.mock.calls[0][0]).toBe(
      `/v0/captain-requests/D7/${verb}?repository=org%2Fteam%2Frepo`,
    );
    const init = lastInit(spy);
    expect(init).toMatchObject({ method: 'POST', credentials: 'include' });
    expect(JSON.parse(String(init.body))).toEqual(
      verb === 'answer' ? { choice: 'A' } : { reason: 'moot', note: 'Resolved' },
    );
    expect(headerOf(init, 'X-CSRF-Token')).toBe('known-session-token');
    expect(headerOf(init, 'X-Fishhawk-Confirmation')).toBe('web_ui');
  });
});
