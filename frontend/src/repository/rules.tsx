import type {
  PostureGate,
  PosturePeriodicBudget,
  PostureStage,
  PostureWorkflow,
  RepoPosture,
  RepoPostureResponse,
} from '@/api/types';
import type { AsyncState } from '@/api/use-async';
import { Details } from '@/components/ui/details';
import { Notice } from '@/components/ui/notice';
import { TextLink } from '@/components/ui/text-link';
import { Fact } from '@/decisions/parts';
import { countWord, durationWords, listWords, plainId } from '@/lib/words';
import { Loaded } from './loaded';

const RULES_FILE = '.fishhawk/workflows.yaml';

const STEPS: Record<string, string> = {
  plan: 'Plan',
  implement: 'Build',
  review: 'Check',
  acceptance: 'Acceptance check',
  merge: 'Merge',
  deploy: 'Deploy',
};

const hasRules = (data: RepoPostureResponse): data is RepoPosture => 'version' in data;

const approvers = (gate: PostureGate) => [
  ...(gate.approvers_any_of ?? []),
  ...(gate.approvers_all_of ?? []),
];

/** From version 2 on, the server doesn't report who may approve. */
const approversUnknown = (rules: RepoPosture) =>
  rules.schema_major >= 2 ||
  rules.workflows.some((w) =>
    w.stages.some((s) => s.gates?.some((g) => g.type === 'approval' && approvers(g).length === 0)),
  );

/** The rules the newest piece of work ran under, one entry for each kind of work. */
export function Rules({ state }: { state: AsyncState<RepoPostureResponse> }) {
  return (
    <Loaded
      state={state}
      loading="Loading the rules…"
      failed="The rules didn't load, so this page can't say what is in force."
    >
      {(data) =>
        hasRules(data) ? (
          <RulesInForce rules={data} />
        ) : (
          <p>No work here has recorded its rules yet, so there is nothing to show.</p>
        )
      }
    </Loaded>
  );
}

function RulesInForce({ rules }: { rules: RepoPosture }) {
  return (
    <div className="space-y-4">
      <p>
        These come from <code className="text-code font-mono">{RULES_FILE}</code>, as used by{' '}
        <TextLink to={`/runs/${encodeURIComponent(rules.run_id)}`}>the newest work</TextLink>.
      </p>
      {!rules.schema_supported && (
        <Notice tone="warning">
          The rules use version {rules.version}, which this Fishhawk server doesn&apos;t know. It
          can&apos;t check them.
        </Notice>
      )}
      {!rules.spec_valid && (
        <Notice tone="warning">
          The rules file has an error, so Fishhawk can&apos;t say what it allows.
          {rules.spec_error && (
            <code className="text-code text-muted block font-mono break-words">
              {rules.spec_error}
            </code>
          )}
        </Notice>
      )}
      {approversUnknown(rules) && (
        <p>
          Fishhawk doesn&apos;t report who may approve under these rules. Approval may still be
          limited to certain people.
        </p>
      )}
      {rules.workflows.length === 0 && rules.spec_valid && (
        <p>The rules don&apos;t describe any kind of work.</p>
      )}
      <div>
        {rules.workflows.map((workflow) => (
          <Details key={workflow.id} label={`Rules for ${plainId(workflow.id)}`}>
            <WorkflowRules workflow={workflow} />
          </Details>
        ))}
      </div>
    </div>
  );
}

function WorkflowRules({ workflow }: { workflow: PostureWorkflow }) {
  return (
    <dl>
      {workflow.stages.map((stage) => (
        <Fact key={stage.id} label={stepName(stage)}>
          {stageRules(stage).join('\n')}
        </Fact>
      ))}
      {!!workflow.budgets?.length && (
        <Fact label="Budget">{workflow.budgets.map(budgetRule).join('\n')}</Fact>
      )}
    </dl>
  );
}

function stepName({ id, type }: PostureStage): string {
  const name = Object.hasOwn(STEPS, type) ? STEPS[type] : plainId(type);
  return id === type ? name : `${name} (${plainId(id)})`;
}

function stageRules(stage: PostureStage): string[] {
  return [
    `Done by ${stage.model ? `${stage.executor}, using ${stage.model}` : stage.executor}.`,
    ...reviewRules(stage),
    ...(stage.gates ?? []).flatMap(gateRules),
    ...stageLimits(stage),
  ];
}

function reviewRules({ reviewers }: PostureStage): string[] {
  const agents = reviewers?.agents ?? [];
  const people = reviewers?.human ?? 0;
  const who = [
    agents.length > 0 &&
      `${countWord(agents.length)} ${agents.length === 1 ? 'agent' : 'agents'} (${agents
        .map((a) => a.model ?? a.provider)
        .join(', ')})`,
    people > 0 && `${countWord(people)} ${people === 1 ? 'person' : 'people'}`,
  ].filter((part) => part !== false);
  return who.length > 0 ? [`Reviewed by ${listWords(who)}.`] : [];
}

function gateRules(gate: PostureGate): string[] {
  const own = gate.autonomy ? [`Sets its own agent limits: ${gate.autonomy}.`] : [];
  if (gate.type !== 'approval') return [`Also waits for: ${plainId(gate.type)}.`, ...own];
  const from = [
    gate.approvers_any_of?.length && `any of ${gate.approvers_any_of.join(', ')}`,
    gate.approvers_all_of?.length && `all of ${gate.approvers_all_of.join(', ')}`,
  ].filter((part) => !!part);
  return [
    from.length > 0
      ? `Needs approval from ${from.join(', and ')}.`
      : 'Needs approval. Fishhawk does not report from whom.',
    ...own,
  ];
}

/** The rules can name a time and a token limit, but Fishhawk doesn't act on either. */
function stageLimits({ budget }: PostureStage): string[] {
  const unenforced = [
    budget?.max_runtime_seconds !== undefined && durationWords(budget.max_runtime_seconds),
    budget?.max_tokens !== undefined && `${budget.max_tokens.toLocaleString('en-US')} tokens`,
  ].filter((part) => part !== false);
  return [
    ...(budget?.limit_usd !== undefined ? [`Cost limit: $${budget.limit_usd}.`] : []),
    ...(unenforced.length > 0
      ? [`Meant to use at most ${listWords(unenforced)}. Fishhawk doesn't enforce this.`]
      : []),
  ];
}

function budgetRule({ limit_usd, period, enforcement }: PosturePeriodicBudget): string {
  const limit = `$${limit_usd} a ${period === 'weekly' ? 'week' : 'month'}.`;
  if (enforcement === 'blocking') return `${limit} New work stops when it runs out.`;
  if (enforcement === 'advisory') return `${limit} Going over it only gives a warning.`;
  return limit;
}
