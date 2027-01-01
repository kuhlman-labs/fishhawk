import type { DisplayPlan } from '@/api/plan';
import type { AsyncState } from '@/api/use-async';
import { Details } from '@/components/ui/details';
import { Fact } from '@/components/ui/fact';
import { Notice } from '@/components/ui/notice';
import { countWord, listWords } from '@/lib/words';
import type { PlanWarnings } from './plan-warnings';

function Model({ model }: { model: NonNullable<DisplayPlan['model']> }) {
  return (
    <p>
      Recommended implementation model: {model.model} ({model.complexity} complexity).{' '}
      {model.rationale}
    </p>
  );
}

function Split({ split, label }: { split: NonNullable<DisplayPlan['children']>; label: string }) {
  return (
    <Fact label={label}>
      {split.rationale && <p>The agent writes, “{split.rationale}”</p>}
      <ol className="list-decimal space-y-2 pl-6">
        {split.parts.map((part, i) => (
          <li key={i}>
            {part.title}
            {part.model && <Model model={part.model} />}
          </li>
        ))}
      </ol>
    </Fact>
  );
}

function Warnings({ state }: { state: AsyncState<PlanWarnings> }) {
  if (state.status === 'loading')
    return (
      <p role="status" className="text-muted">
        Loading recorded warnings…
      </p>
    );
  const { warnings, incomplete } =
    state.status === 'ok' ? state.data : { warnings: [], incomplete: true };
  if (!incomplete && !warnings.length) return null;
  return (
    <Notice tone="warning">
      {warnings.length > 0 && (
        <>
          <p>Latest warnings recorded for this step. They may refer to another revision.</p>
          <ul className="list-disc pl-5 whitespace-pre-wrap">
            {warnings.map((warning, i) => (
              <li key={i}>{warning}</li>
            ))}
          </ul>
        </>
      )}
      {incomplete && (
        <p>Fishhawk couldn&apos;t read all recorded warnings. Reload the page to try again.</p>
      )}
    </Notice>
  );
}

/** Consequences stay visible. Each supporting list opens independently. */
export function PlanEvidence({
  plan,
  warnings,
}: {
  plan: DisplayPlan;
  warnings: AsyncState<PlanWarnings>;
}) {
  const { decision, children, phases, irreducible, gaps, exclusions, removals, checks } = plan;
  function counted(label: string, section: string, length: number) {
    return `${label} (${gaps.has(section) ? 'incomplete' : countWord(length)})`;
  }
  return (
    <div className="space-y-4 [overflow-wrap:anywhere] empty:hidden">
      {gaps.size > 0 && (
        <Notice tone="warning">
          Fishhawk couldn&apos;t read the whole plan. Check {listWords([...gaps])}.
        </Notice>
      )}
      {plan.partial && (
        <Notice tone="warning">
          <p>Partial delivery. The issue stays open after merge.</p>
          {plan.remaining && (
            <>
              <p>What remains, in the agent’s words</p>
              <blockquote className="whitespace-pre-wrap">“{plan.remaining}”</blockquote>
            </>
          )}
        </Notice>
      )}
      {(decision || children || phases || irreducible || plan.model) && (
        <dl>
          {decision && (
            <Fact label="New architectural decision proposed by the agent">
              <p>{decision.decision}</p>
              <p>{decision.rationale}</p>
              {decision.adrs.length > 0 && <p>Related ADRs: {decision.adrs.join(', ')}</p>}
            </Fact>
          )}
          {children && (
            <Split
              split={children}
              label={counted('Child runs', children.section, children.parts.length)}
            />
          )}
          {phases && (
            <Split
              split={phases}
              label={counted('Proposed issue phases', phases.section, phases.parts.length)}
            />
          )}
          {irreducible && (
            <Fact label="The agent says the change can’t be split">
              <p>{irreducible.rationale}</p>
              {irreducible.basis}
            </Fact>
          )}
          {plan.model && (
            <Fact label="Agent’s recommendation">
              <Model model={plan.model} />
            </Fact>
          )}
        </dl>
      )}
      {plan.noSurface && (
        <Notice tone="warning">
          The plan declares no observable acceptance surface. Approval omits the acceptance step.
        </Notice>
      )}
      {checks.some((c) => c.skip) && (
        <Notice tone="warning">The agent expects acceptance checks to be skipped.</Notice>
      )}
      {checks.some((c) => c.live) && (
        <Notice tone="warning">Some checks need live validation.</Notice>
      )}
      <Warnings state={warnings} />
      {exclusions.length > 0 && (
        <Details label={counted('Out of scope', 'exclusions', exclusions.length)}>
          <ul className="list-disc space-y-2 pl-5 whitespace-pre-wrap">
            {exclusions.map((item, i) => (
              <li key={i}>{item}</li>
            ))}
          </ul>
        </Details>
      )}
      {removals.length > 0 && (
        <Details label={counted('Paths removed from scope', 'scope removals', removals.length)}>
          <ul className="space-y-2 whitespace-pre-wrap">
            {removals.map((item, i) => (
              <li key={i}>
                <code className="text-code font-mono">{item.path}</code> — {item.reason}
              </li>
            ))}
          </ul>
        </Details>
      )}
      {checks.length > 0 && (
        <Details label={counted('Acceptance checks', 'acceptance checks', checks.length)}>
          <ul className="space-y-3 whitespace-pre-wrap">
            {checks.map((check, i) => (
              <li key={i}>
                <p>
                  {check.id} ·{' '}
                  {check.blocking === undefined
                    ? 'Blocking status unknown'
                    : check.blocking
                      ? 'Blocking'
                      : 'Advisory'}
                </p>
                <p>{check.statement}</p>
                {check.skip && <p>Expected to be skipped.</p>}
                {check.basis && <p>Basis: {check.basis}</p>}
                {check.live && <p>Requires live validation.</p>}
              </li>
            ))}
          </ul>
        </Details>
      )}
    </div>
  );
}
