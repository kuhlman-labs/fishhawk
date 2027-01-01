import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { fireEvent, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { AttentionList } from '@/api/types';
import { list, serve } from '@/test-api';
import { PlanDecision } from './plan';

type Node = {
  $ref?: string;
  items?: Node;
  properties?: Record<string, Node>;
  [key: string]: unknown;
};
const schema = JSON.parse(
  readFileSync(resolve(__dirname, '../../../docs/spec/plan-standard-v1.schema.json'), 'utf8'),
) as Node & { $defs: Record<string, Node> };

// Definitions are visited at their references. The remaining keywords carry data, not schemas.
const nonBranches = new Set([
  '$defs',
  '$schema',
  '$id',
  'title',
  'description',
  'type',
  'required',
  'enum',
  'const',
  'minLength',
  'maxLength',
  'minItems',
  'minimum',
  'format',
  'pattern',
  'default',
  'x-coerce-principal',
  'x-coerce-defaults',
  'x-intended-required',
]);

// Follow references at every use site. A shared definition can have a different
// display contract under a phase, a child run and the parent plan.
function paths(root: typeof schema) {
  const found = new Set<string>();
  function walk(node: Node, prefix: string) {
    for (const [key, value] of Object.entries(node)) {
      if (nonBranches.has(key) || ['$ref', 'items', 'properties'].includes(key)) continue;
      if (key === 'additionalProperties' && typeof value === 'boolean') continue;
      if (['allOf', 'anyOf', 'oneOf'].includes(key)) {
        for (const branch of value as Node[]) walk(branch, prefix);
      } else if (['if', 'then', 'else'].includes(key)) {
        walk(value as Node, prefix);
      } else throw new Error('Unsupported schema keyword: ' + key);
    }
    if (node.$ref) {
      if (!node.$ref.startsWith('#/$defs/')) throw new Error('Unexpected reference at ' + prefix);
      walk(root.$defs[node.$ref.slice('#/$defs/'.length)], prefix);
    }
    if (node.items) walk(node.items, prefix + '[]');
    for (const [key, value] of Object.entries(node.properties ?? {})) {
      const path = prefix ? prefix + '.' + key : key;
      found.add(path);
      walk(value, path);
    }
  }
  walk(root, '');
  return found;
}

const shared = {
  summary: 'Index project titles.',
  scope: '1 file, about 137 lines',
  'scope.files': 'Planned files',
  'scope.files[].path': 'index/title.go',
  'scope.files[].operation': 'Delete',
  'scope.estimated_lines_changed': 'about 137 lines',
  approach: 'Show the steps, files and tests',
  'approach[].step': 7,
  'approach[].description': 'Remove the legacy index.',
  verification: 'If it goes wrong',
  'verification.test_strategy': 'Run lookups twice.',
  'verification.rollback_plan': 'Restore the old table.',
  'verification.out_of_scope': 'Searching archived projects.',
  'verification.acceptance_criteria': 'Acceptance checks (one)',
  'verification.acceptance_criteria[].id': 'AC-91',
  'verification.acceptance_criteria[].statement': 'Results include all titles.',
  'verification.acceptance_criteria[].blocking': 'AC-91 · Advisory',
  'verification.acceptance_criteria[].skip_expected': 'Expected to be skipped.',
  'verification.acceptance_criteria[].expectation_basis': 'TestPreviewSearch',
  'verification.acceptance_criteria[].requires_live_validation': 'Requires live validation.',
  risks_and_assumptions: 'Index growth.',
  model_recommendation: 'Agent’s recommendation',
  'model_recommendation.implement_model': 'parent-model',
  'model_recommendation.rationale': 'Touches multiple packages.',
  'model_recommendation.complexity_assessed': 'high complexity',
  scope_removals: 'Paths removed from scope (one)',
  'scope_removals[].path': 'server/legacy.go',
  'scope_removals[].reason': 'Already migrated.',
  new_architectural_decision: 'New architectural decision',
  'new_architectural_decision.rationale': 'One source of truth.',
  'new_architectural_decision.related_adrs': 'ADR-091',
  'new_architectural_decision.decision_summary': 'Move ownership to search.',
  delivery: 'Partial delivery',
  remaining_scope: 'Migrate tags next.',
};
const children = {
  decomposition: 'Child runs (two)',
  'decomposition.rationale': 'Separate budgets.',
  'decomposition.sub_plans': 'Build data.',
  'decomposition.sub_plans[].title': 'Read data.',
  'decomposition.sub_plans[].model_recommendation': 'Recommended implementation model: child-model',
  'decomposition.sub_plans[].model_recommendation.implement_model': 'child-model',
  'decomposition.sub_plans[].model_recommendation.rationale': 'One accessor.',
  'decomposition.sub_plans[].model_recommendation.complexity_assessed': 'low complexity',
};
const phases = {
  split_proposal: 'Proposed issue phases (two)',
  'split_proposal.rationale': 'Land independently.',
  'split_proposal.phases': 'Expand schema.',
  'split_proposal.phases[].title': 'Contract schema.',
};
const atomic = {
  irreducible: 'The agent says the change can’t be split',
  'irreducible.rationale': 'Compiles together.',
  'irreducible.atomicity_basis': 'Shared receiver type.',
  'verification.acceptance_surface': 'Approval omits the acceptance step.',
};

const omitted: Record<string, string> = {
  plan_version: 'Selects the reader and carries no proposed change.',
  ticket_reference: 'The planning step owns the issue link.',
  'ticket_reference.type': 'The issue provider is provenance on the step.',
  'ticket_reference.url': 'The decision links back to work instead of using an agent URL.',
  'ticket_reference.id': 'The question already identifies the work by title.',
  generated_by: 'Authorship belongs to the planning step.',
  'generated_by.agent': 'The step names the planning agent.',
  'generated_by.model': 'The author model is separate from the proposed implementation model.',
  'generated_by.version': 'Agent release metadata does not describe approval consequences.',
  'generated_by.timestamp': 'The question shows how long the decision has waited.',
  predicted_runtime_minutes: 'Runtime versus the resolved budget belongs to #5317.',
  predicted_runtime_confidence: 'Estimate confidence belongs with the budget comparison in #5317.',
  raw_predicted_runtime_minutes:
    'The uncalibrated estimate is part of the budget comparison in #5317.',
  'verification.acceptance_criteria[].source': 'Criterion origin is traceability metadata.',
  'verification.acceptance_criteria[].source_ref':
    'Issue anchors support tracing criterion origin.',
  'verification.acceptance_criteria[].rationale':
    'Explains inference of a criterion whose statement is shown.',
  'verification.acceptance_criteria[].verify_hint': 'Execution guidance for the acceptance agent.',
  'verification.acceptance_criteria[].preconditions':
    'Setup instructions for the acceptance agent.',
  'decomposition.sub_plans[].scope_hint': 'Ordered titles identify the slices in this decision.',
  'decomposition.sub_plans[].scope': 'Child scope narrows the parent file list at dispatch.',
  'decomposition.sub_plans[].scope.files': 'The parent file list already covers proposed edits.',
  'decomposition.sub_plans[].scope.files[].path': 'Child file assignment belongs to dispatch.',
  'decomposition.sub_plans[].scope.files[].operation': 'Operations are shown on the parent scope.',
  'decomposition.sub_plans[].scope.estimated_lines_changed':
    'The size shown is the parent estimate.',
  'decomposition.sub_plans[].depends_on': 'Wave scheduling belongs to child dispatch.',
  'decomposition.sub_plans[].predicted_runtime_minutes':
    'Slice estimates need the budget context in #5317.',
  'decomposition.sub_plans[].predicted_runtime_confidence':
    'Slice confidence belongs with estimates in #5317.',
  'split_proposal.phases[].scope_hint': 'The proposal identifies phases by ordered title.',
  'split_proposal.phases[].scope': 'Each phase will have its own plan.',
  'split_proposal.phases[].scope.files':
    'The proposal summarizes phases alongside the parent file list.',
  'split_proposal.phases[].scope.files[].path':
    'File allocation belongs to the individual phase plan.',
  'split_proposal.phases[].scope.files[].operation':
    'Per-phase operations belong to the individual phase plan.',
  'split_proposal.phases[].scope.estimated_lines_changed':
    'The decision shows the estimate for this plan.',
  'split_proposal.phases[].depends_on': 'Scheduling edges belong to phase execution.',
  over_cap: 'A planner hint cannot determine whether the server file cap is exceeded.',
  surface_sweep_exemptions: 'Internal sweep exceptions explain coupled-file checks to reviewers.',
  'surface_sweep_exemptions[].pattern': 'Internal sweep rule identifier.',
  'surface_sweep_exemptions[].sibling': 'A sweep sibling is outside the proposed file operations.',
  'surface_sweep_exemptions[].reason': 'Justification for suppressing an internal sweep finding.',
  counterfactuals: 'Runner mutation recipes are execution metadata.',
  'counterfactuals[].control_path': 'Mutation target belongs to the runner.',
  'counterfactuals[].mutation': 'Implementation of a temporary negative test.',
  'counterfactuals[].mutation.find': 'Runner search string for temporary edits.',
  'counterfactuals[].mutation.replace': 'Runner replacement text never ships.',
  'counterfactuals[].mutation.patch': 'Temporary runner patch is outside the proposed diff.',
  'counterfactuals[].tests': 'Test selectors for the mutation harness.',
  'counterfactuals[].tests.run': 'Runner test name filter.',
  'counterfactuals[].tests.package': 'Runner test package selector.',
  'counterfactuals[].expect': 'Fixed negative outcome for mutation tests.',
};

function account(root: typeof schema, reasons = omitted) {
  const missing = paths(root);
  const claim = (path: string) => {
    if (path.includes('*') || !missing.delete(path))
      throw new Error('Stale, overlapping or wildcard entry: ' + path);
  };
  for (const group of [shared, children, phases, atomic]) Object.keys(group).forEach(claim);
  for (const [path, reason] of Object.entries(reasons)) {
    if (!reason.trim()) throw new Error('Missing omission reason: ' + path);
    claim(path);
  }
  if (missing.size)
    throw new Error(
      'Update plan evidence, frontend/README.md and frontend/STYLE_GUIDE.md for ' +
        [...missing].join(', '),
    );
}

const scope = {
  files: [{ path: 'index/title.go', operation: 'delete' }],
  estimated_lines_changed: 137,
};
const verification = {
  test_strategy: 'Run lookups twice.',
  rollback_plan: 'Restore the old table.',
  out_of_scope: ['Searching archived projects.'],
  acceptance_criteria: [
    {
      id: 'AC-91',
      statement: 'Results include all titles.',
      source: 'explicit',
      blocking: false,
      skip_expected: true,
      expectation_basis: 'TestPreviewSearch',
      requires_live_validation: true,
    },
  ],
};
const child = {
  scope_hint: 'Index.',
  predicted_runtime_minutes: 4,
  predicted_runtime_confidence: 'medium',
};
const content = {
  plan_version: 'standard_v1',
  summary: 'Index project titles.',
  scope,
  verification,
  approach: [{ step: 7, description: 'Remove the legacy index.' }],
  risks_and_assumptions: ['Index growth.'],
  delivery: 'partial',
  remaining_scope: 'Migrate tags next.',
  new_architectural_decision: {
    decision_summary: 'Move ownership to search.',
    rationale: 'One source of truth.',
    related_adrs: ['ADR-091'],
  },
  model_recommendation: {
    implement_model: 'parent-model',
    complexity_assessed: 'high',
    rationale: 'Touches multiple packages.',
  },
  scope_removals: [{ path: 'server/legacy.go', reason: 'Already migrated.' }],
};

afterEach(() => {
  vi.unstubAllGlobals();
  vi.unstubAllEnvs();
});

describe('every plan field is accounted for', () => {
  it('matches the canonical schema exactly', () => account(schema));
  it.each(['allOf', 'anyOf', 'oneOf', 'if', 'then', 'else'])(
    'rejects a field declared only inside %s',
    (keyword) => {
      const branch = { properties: { branch_only: {} } };
      const value = keyword.endsWith('Of') ? [branch] : branch;
      expect(() => account({ ...schema, [keyword]: value })).toThrow('branch_only');
    },
  );
  it.each(['not', 'additionalProperties'])('rejects an unsupported sub-schema in %s', (key) => {
    const copy = { ...schema, [key]: { properties: { hidden: {} } } };
    expect(() => account(copy)).toThrow('Unsupported schema keyword: ' + key);
  });
  it('names a reference outside the local definitions', () => {
    const copy = structuredClone(schema);
    copy.properties!.scope = { $ref: 'other.json' };
    expect(() => account(copy)).toThrow('Unexpected reference at scope');
  });
  it.each([
    ['root', 'new_field'],
    ['verification', 'verification.new_field'],
    ['acceptance-criterion', 'verification.acceptance_criteria[].new_field'],
    ['scope-file', 'split_proposal.phases[].scope.files[].new_field'],
  ])('rejects a new schema field under %s', (where, path) => {
    const copy = structuredClone(schema);
    const node = where === 'root' ? copy : copy.$defs[where];
    node.properties!.new_field = {};
    expect(() => account(copy)).toThrow(path);
  });
  it.each([
    ['over_cap', '  '],
    ['summary', 'Duplicate'],
    ['old', 'Stale'],
    ['verification.*', 'Wildcard'],
  ])('rejects invalid inventory entry %s', (key, value) => {
    expect(() => account(schema, { ...omitted, [key]: value })).toThrow(key);
  });
  it.each([
    [
      'children',
      { ...shared, ...children },
      {
        decomposition: {
          rationale: 'Separate budgets.',
          sub_plans: [
            {
              ...child,
              title: 'Build data.',
              model_recommendation: {
                implement_model: 'child-model',
                complexity_assessed: 'low',
                rationale: 'One accessor.',
              },
            },
            { ...child, title: 'Read data.' },
          ],
        },
      },
    ],
    [
      'phases',
      phases,
      {
        split_proposal: {
          rationale: 'Land independently.',
          phases: [
            { title: 'Expand schema.', scope },
            { title: 'Contract schema.', scope },
          ],
        },
      },
    ],
    [
      'atomic',
      atomic,
      {
        irreducible: { rationale: 'Compiles together.', atomicity_basis: 'Shared receiver type.' },
        verification: { ...verification, acceptance_surface: 'none' },
      },
    ],
  ] as const)('renders the mapped %s fields on the real decision', async (_, expected, extra) => {
    vi.stubEnv('TZ', 'UTC');
    const golden = JSON.parse(
      readFileSync(resolve(__dirname, '../../../testdata/wire/attention_list.json'), 'utf8'),
    ) as AttentionList;
    const item = golden.items.find((entry) => entry.kind === 'plan_gate')!;
    const stage = '/v0/stages/' + item.stage_id;
    serve({
      [stage]: { id: item.stage_id, run_id: item.run_id, type: 'plan', state: 'awaiting_approval' },
      [stage + '/artifacts']: list({
        id: 'selected',
        stage_id: item.stage_id,
        kind: 'plan',
        schema_version: 'standard_v1',
        created_at: '2026-11-25T00:00:00Z',
        content: { ...content, ...extra },
      }),
      ['/v0/runs/' + item.run_id + '/audit']: list(),
    });
    render(
      <MemoryRouter>
        <PlanDecision item={item} incomplete={false} />
      </MemoryRouter>,
    );
    await screen.findByRole('button', { name: 'Approve plan' });
    for (const toggle of document.querySelectorAll('summary')) fireEvent.click(toggle);
    for (const [path, value] of Object.entries(expected)) {
      const hint = path + ' — check frontend/README.md and frontend/STYLE_GUIDE.md';
      if (path === 'approach[].step')
        expect(screen.getByText('Remove the legacy index.'), hint).toHaveAttribute(
          'value',
          String(value),
        );
      else if (path === 'scope.files')
        expect(screen.getByRole('list', { name: String(value) }), hint).toBeVisible();
      else expect(screen.queryByText(String(value), { exact: false }), hint).toBeVisible();
    }
  });
});
