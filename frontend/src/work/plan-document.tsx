import type { DisplayPlan } from '@/api/plan';
import { Fact } from '@/components/ui/fact';
import { SectionTitle } from '@/components/ui/page';
import { OutLink } from '@/components/ui/text-link';
import { FileList } from './file-list';
import { PlanEvidence } from './plan-evidence';
import type { usePlanWarnings } from './plan-warnings';

const CHANGES: Record<string, string> = {
  create: 'New',
  modify: 'Changed',
  delete: 'Deleted',
};

/** A plan reads as a document. All of it was written by an agent, so it stays text. */
export function PlanDocument({
  plan,
  warnings,
}: {
  plan: DisplayPlan;
  warnings: ReturnType<typeof usePlanWarnings>;
}) {
  const { files, lines, risks, issue, writer } = plan;
  return (
    <>
      <section>
        <SectionTitle>The agent’s plan</SectionTitle>
        {plan.summary && <p className="break-words whitespace-pre-wrap">{plan.summary}</p>}
      </section>
      <PlanEvidence plan={plan} warnings={warnings} />

      <section>
        <SectionTitle>Risks and assumptions</SectionTitle>
        {risks.length === 0 ? (
          <p>
            {plan.gaps.has('risks') ? 'Unknown' : 'None. The plan names no risks or assumptions.'}
          </p>
        ) : (
          <ul className="list-disc space-y-2 pl-5">
            {risks.map((risk, i) => (
              <li key={i} className="break-words whitespace-pre-wrap">
                {risk}
              </li>
            ))}
          </ul>
        )}
      </section>

      <section>
        <SectionTitle>Steps</SectionTitle>
        <ol className="list-decimal space-y-3 pl-6">
          {plan.steps.map((step) => (
            <li key={step.step} value={step.step} className="break-words whitespace-pre-wrap">
              {step.description}
            </li>
          ))}
        </ol>
      </section>

      <section>
        <SectionTitle>Tests and undoing it</SectionTitle>
        <dl>
          <Fact label="Tests">{plan.tests ?? 'Unknown'}</Fact>
          <Fact label="How to undo it">{plan.rollback ?? 'Unknown'}</Fact>
        </dl>
      </section>

      <section>
        <SectionTitle>Files</SectionTitle>
        {lines !== undefined && (
          <p className="text-muted mb-3">About {lines} lines, by the agent&apos;s estimate.</p>
        )}
        {!files.length ? (
          <p>Unknown</p>
        ) : (
          <FileList
            files={files.map((f) => ({
              path: f.path,
              note: CHANGES[f.operation],
            }))}
          />
        )}
      </section>

      <section>
        <SectionTitle>Where it came from</SectionTitle>
        <dl>
          <Fact label="Issue">
            {issue ? <OutLink href={issue.url}>{issue.id}</OutLink> : 'Unknown'}
          </Fact>
          <Fact label="Written by">
            {writer ? [writer.agent, writer.model].join(', ') : 'Unknown'}
          </Fact>
        </dl>
      </section>
    </>
  );
}
