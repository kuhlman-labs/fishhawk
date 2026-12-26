import type { StandardV1Plan } from '@/api/plan';
import { Fact } from '@/components/ui/fact';
import { SectionTitle } from '@/components/ui/page';
import { OutLink } from '@/components/ui/text-link';
import { FileList } from './file-list';

const CHANGES: Record<string, string> = {
  create: 'New',
  modify: 'Changed',
  delete: 'Deleted',
};

/** A plan reads as a document. All of it was written by an agent, so it stays text. */
export function PlanDocument({ plan }: { plan: StandardV1Plan }) {
  const files = plan.scope?.files ?? [];
  const lines = plan.scope?.estimated_lines_changed;
  const risks = plan.risks_and_assumptions ?? [];
  return (
    <>
      <p className="break-words whitespace-pre-wrap">{plan.summary}</p>

      <section>
        <SectionTitle>Risks and assumptions</SectionTitle>
        {risks.length === 0 ? (
          <p>None. The plan names no risks or assumptions.</p>
        ) : (
          <ul className="list-disc space-y-2 pl-5">
            {risks.map((risk, i) => (
              <li key={i} className="break-words">
                {risk}
              </li>
            ))}
          </ul>
        )}
      </section>

      <section>
        <SectionTitle>Steps</SectionTitle>
        <ol className="list-decimal space-y-3 pl-6">
          {(plan.approach ?? []).map((step) => (
            <li key={step.step} value={step.step} className="break-words whitespace-pre-wrap">
              {step.description}
            </li>
          ))}
        </ol>
      </section>

      <section>
        <SectionTitle>Tests and undoing it</SectionTitle>
        <dl>
          <Fact label="Tests">{plan.verification?.test_strategy || 'The plan names none.'}</Fact>
          <Fact label="How to undo it">
            {plan.verification?.rollback_plan || "The plan doesn't say."}
          </Fact>
        </dl>
      </section>

      <section>
        <SectionTitle>Files</SectionTitle>
        {lines !== undefined && (
          <p className="text-muted mb-3">About {lines} lines, by the agent&apos;s estimate.</p>
        )}
        <FileList
          files={files.map((f) => ({
            path: f.path,
            note: Object.hasOwn(CHANGES, f.operation) ? CHANGES[f.operation] : f.operation,
          }))}
        />
      </section>

      <section>
        <SectionTitle>Where it came from</SectionTitle>
        <dl>
          <Fact label="Issue">
            {plan.ticket_reference?.url ? (
              <OutLink href={plan.ticket_reference.url}>{plan.ticket_reference.id}</OutLink>
            ) : (
              'Unknown'
            )}
          </Fact>
          <Fact label="Written by">
            {[plan.generated_by?.agent, plan.generated_by?.model].filter(Boolean).join(', ') ||
              'Unknown'}
          </Fact>
        </dl>
      </section>
    </>
  );
}
