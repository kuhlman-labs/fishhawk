import { api } from './client';
import type { Artifact } from './types';

/*
 * standard_v1 plan artifact. Mirrors docs/spec/plan-standard-v1.schema.json.
 * Frozen at Day 21 (~2026-05-20) per MVP_SPEC §8 — every future schema
 * version (standard_v2, ...) lands as a sibling type and is selected
 * by Artifact.schema_version, never by mutating this one in place.
 */
export type PlanVersion = 'standard_v1';

export interface ScopeFile {
  path: string;
  operation: 'create' | 'modify' | 'delete';
}

export interface ApproachStep {
  step: number;
  description: string;
}

export interface StandardV1Plan {
  plan_version: PlanVersion;
  ticket_reference: {
    type: 'github_issue';
    url: string;
    id: string;
  };
  generated_by: {
    agent: string;
    model: string;
    version?: string;
    timestamp: string;
  };
  summary: string;
  scope: {
    files: ScopeFile[];
    estimated_lines_changed?: number;
  };
  approach: ApproachStep[];
  verification: {
    test_strategy: string;
    rollback_plan: string;
  };
  risks_and_assumptions?: string[];
}

/**
 * A narrow check sufficient to gate on before treating an artifact's
 * content as a standard_v1 plan. The backend has already validated the
 * full schema on ingest, so this exists only to defend against drift
 * (e.g., a future runner emitting standard_v2 that the SPA hasn't
 * learned to render yet).
 */
export function isStandardV1Plan(content: unknown): content is StandardV1Plan {
  if (typeof content !== 'object' || content === null) return false;
  const c = content as Record<string, unknown>;
  return c.plan_version === 'standard_v1';
}

function record(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function text(value: unknown): value is string {
  return typeof value === 'string' && value.trim() !== '';
}

// Date.parse alone drops the sub-millisecond part of Go's RFC3339Nano timestamps.
function createdAt(value: string) {
  const time = /^(.*T\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?(Z|[+-]\d\d:\d\d)$/.exec(value);
  if (!time) return null;
  const wholeMilliseconds = Date.parse(time[1] + time[3]);
  if (!Number.isFinite(wholeMilliseconds)) return null;
  return BigInt(wholeMilliseconds) * 1_000_000n + BigInt((time[2] ?? '').padEnd(9, '0'));
}

export type PlanSelection =
  { status: 'empty' | 'unsupported' | 'unreadable' } | { status: 'selected'; artifact: Artifact };

/** stagePlans filters by version before sorting. The step reports even an unsupported newest plan. */
export function selectPlan(
  items: Artifact[],
  stageId: string,
  view: 'decision' | 'step',
): PlanSelection {
  let newest: Artifact | undefined;
  let latest: bigint | undefined;
  if (!Array.isArray(items)) return { status: 'unreadable' };
  for (const item of items) {
    if (!item || item.stage_id !== stageId || item.kind !== 'plan') continue;
    if (view === 'decision' && item.schema_version !== 'standard_v1') continue;
    const time = createdAt(item.created_at);
    if (time === null) return { status: 'unreadable' };
    if (latest === undefined || time > latest) {
      newest = item;
      latest = time;
    }
  }
  if (!newest) return { status: 'empty' };
  if (newest.schema_version !== 'standard_v1') return { status: 'unsupported' };
  if (!text(newest.id)) return { status: 'unreadable' };
  return { status: 'selected', artifact: newest };
}

export async function loadPlan(artifact: Artifact) {
  const { id, stage_id } = artifact;
  const row = artifact.content === undefined ? await api.getArtifact(id) : artifact;
  if (
    row.id !== id ||
    row.stage_id !== stage_id ||
    row.kind !== 'plan' ||
    row.schema_version !== 'standard_v1'
  )
    return null;
  const plan = readPlan(row.content);
  return plan && { id, plan };
}

export type DisplayPlan = NonNullable<ReturnType<typeof readPlan>>;

/** Project only what the plan screens use. Keep readable evidence alongside named gaps. */
export function readPlan(content: unknown) {
  if (!record(content) || !isStandardV1Plan(content)) return null;
  const gaps = new Set<string>();
  function required(value: unknown, section: string) {
    if (text(value)) return value;
    gaps.add(section);
    return undefined;
  }
  function fields(value: unknown, section: string): Record<string, unknown> {
    if (record(value)) return value;
    gaps.add(section);
    return {};
  }
  function list<T>(
    value: unknown,
    section: string,
    read: (item: unknown) => T | undefined,
    min = 0,
  ): T[] {
    if (value === undefined && min === 0) return [];
    if (!Array.isArray(value)) {
      gaps.add(section);
      return [];
    }
    const items = value.map(read).filter((item): item is T => item !== undefined);
    if (items.length !== value.length || items.length < min) gaps.add(section);
    return items;
  }
  const line = (item: unknown) => (text(item) ? item : undefined);
  function optionalLines(value: unknown, section: string) {
    const strings = list(value, section, (item) => (typeof item === 'string' ? item : undefined));
    return strings.filter(text);
  }
  const summary = required(content.summary, 'summary');
  const scope = fields(content.scope, 'files');
  const files = list<ScopeFile>(
    scope.files,
    'files',
    (item) => {
      if (!record(item) || !text(item.path)) return;
      const { operation } = item;
      if (operation === 'modify' || operation === 'delete' || operation === 'create')
        return { path: item.path, operation };
    },
    1,
  );
  const estimate = scope.estimated_lines_changed;
  const lines =
    typeof estimate === 'number' && Number.isSafeInteger(estimate) && estimate >= 0
      ? estimate
      : undefined;
  if (estimate !== undefined && lines === undefined) gaps.add('line estimate');
  const risks = optionalLines(content.risks_and_assumptions, 'risks');
  const steps = list<ApproachStep>(
    content.approach,
    'steps',
    (item) => {
      if (!record(item) || !text(item.description)) return;
      const { step, description } = item;
      if (typeof step === 'number' && Number.isSafeInteger(step) && step > 0)
        return { step, description };
    },
    1,
  );
  const verification = fields(content.verification, 'verification');
  const tests = required(verification.test_strategy, 'tests');
  const rollback = required(verification.rollback_plan, 'rollback');
  const exclusions = optionalLines(verification.out_of_scope, 'exclusions');
  const removals = list(content.scope_removals, 'scope removals', (item) => {
    if (record(item) && text(item.path) && text(item.reason))
      return { path: item.path, reason: item.reason };
  });
  const noSurface = verification.acceptance_surface === 'none';
  if (verification.acceptance_surface !== undefined && !noSurface) gaps.add('acceptance surface');
  const checks = list(verification.acceptance_criteria, 'acceptance checks', (item) => {
    if (!record(item) || !text(item.id) || !text(item.statement)) return;
    function flag(value: unknown, fallback: boolean) {
      if (value === undefined) return fallback;
      if (typeof value === 'boolean') return value;
      gaps.add('acceptance checks');
      return undefined;
    }
    const skip = flag(item.skip_expected, false);
    const basis =
      skip || item.expectation_basis !== undefined
        ? required(item.expectation_basis, 'acceptance checks')
        : undefined;
    if (noSurface && !skip) gaps.add('acceptance checks');
    return {
      id: item.id,
      statement: item.statement,
      blocking: flag(item.blocking, true),
      skip,
      basis,
      live: flag(item.requires_live_validation, false),
    };
  });

  const partial = content.delivery === 'partial';
  const remaining = partial ? required(content.remaining_scope, 'remaining scope') : undefined;
  if (
    !partial &&
    ((content.delivery !== undefined && content.delivery !== 'full') ||
      content.remaining_scope !== undefined)
  )
    gaps.add('delivery');

  function architecture(value: unknown) {
    if (value === undefined) return;
    const section = 'architectural decision';
    const data = fields(value, section);
    if (data.related_adrs === undefined) gaps.add(section);
    return {
      decision: required(data.decision_summary, section),
      rationale: required(data.rationale, section),
      adrs: list(data.related_adrs, section, line),
    };
  }
  function recommendation(value: unknown) {
    if (value === undefined) return;
    const section = 'model recommendation';
    const data = fields(value, section);
    const complexity = data.complexity_assessed;
    if (complexity !== 'low' && complexity !== 'medium' && complexity !== 'high') {
      gaps.add(section);
      return;
    }
    const model = required(data.implement_model, section);
    const rationale = required(data.rationale, section);
    if (model && rationale) return { model, complexity, rationale };
  }
  function split(value: unknown, key: 'sub_plans' | 'phases') {
    if (value === undefined) return;
    const section = key === 'sub_plans' ? 'child runs' : 'issue phases';
    const data = fields(value, section);
    const parts = list(
      data[key],
      section,
      (item) => {
        if (!record(item) || !text(item.title)) return;
        return {
          title: item.title,
          model: key === 'sub_plans' ? recommendation(item.model_recommendation) : undefined,
        };
      },
      2,
    );
    return { section, rationale: required(data.rationale, section), parts };
  }
  const children = split(content.decomposition, 'sub_plans');
  const phases = split(content.split_proposal, 'phases');
  const atomic =
    content.irreducible === undefined
      ? undefined
      : fields(content.irreducible, 'reason the change cannot be split');
  if (phases && (children || atomic)) gaps.add('conflicting split declarations');
  const basis = atomic?.atomicity_basis;
  if (basis !== undefined && typeof basis !== 'string') gaps.add('atomicity basis');
  const irreducible = atomic && {
    rationale: required(atomic.rationale, 'reason the change cannot be split'),
    basis: line(basis),
  };
  const decision = architecture(content.new_architectural_decision);
  const model = recommendation(content.model_recommendation);

  // Only the step displays provenance. It cannot supply missing decision evidence.
  const ticket = content.ticket_reference;
  const author = content.generated_by;
  const issue =
    record(ticket) && text(ticket.id) && text(ticket.url)
      ? { id: ticket.id, url: ticket.url }
      : undefined;
  const writer =
    record(author) && text(author.agent) && text(author.model)
      ? { agent: author.agent, model: author.model }
      : undefined;
  return {
    summary,
    files,
    lines,
    risks,
    steps,
    tests,
    rollback,
    exclusions,
    removals,
    noSurface,
    checks,
    partial,
    remaining,
    decision,
    children,
    phases,
    irreducible,
    model,
    issue,
    writer,
    gaps,
    canAnswer: [...gaps].every((section) => section === 'model recommendation'),
  };
}
