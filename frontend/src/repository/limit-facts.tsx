import type { RepoDelegationEscalation, RepoDelegationWorkflow } from '@/api/captain';
import { Details } from '@/components/ui/details';
import { Fact } from '@/decisions/parts';
import { countWord, listWords, plainId } from '@/lib/words';
import { actionName, answersFor, eventName, LEVELS } from './limit-words';

/*
 * Everything a confirmation covers for one kind of work. A captain confirms
 * all of it, so nothing the server reports may be left out here.
 */
export function LimitFacts({ workflow }: { workflow: RepoDelegationWorkflow }) {
  const { autonomy, must_page_human: calls, model_policy: models, escalations } = workflow;
  return (
    <div>
      <dl>
        <Fact label="Overall level">
          {autonomy ? LEVELS[autonomy] : 'None set. The answers below are what counts.'}
        </Fact>
        {answersFor(workflow).map(({ action, answer }) => (
          <Fact key={action} label={actionName(action)}>
            {answer}
          </Fact>
        ))}
        {!!calls?.length && (
          <Fact label="Always calls a person for">{listWords(calls.map(eventName))}</Fact>
        )}
      </dl>
      <p className="text-small text-muted border-line border-t py-3">
        A single step can set its own limits, which are not included here.
      </p>
      {!!escalations?.length && (
        <Details label={`Stricter limits for certain changes (${countWord(escalations.length)})`}>
          <ol className="space-y-6">
            {escalations.map((escalation, i) => (
              <li key={i}>
                <Escalation escalation={escalation} />
              </li>
            ))}
          </ol>
        </Details>
      )}
      {models && (
        <Details label="Models agents may use">
          <dl>
            <Fact label="Chosen by">
              {models.strategy === 'follow_plan_recommendation'
                ? "The plan's recommendation"
                : models.strategy === 'explicit_defaults'
                  ? 'The defaults in the rules'
                  : 'Not stated'}
            </Fact>
            {Object.entries(models.defaults ?? {}).map(([step, model]) => (
              <Fact key={step} label={`Default for ${plainId(step)}`}>
                {model}
              </Fact>
            ))}
            {models.allowed && <Fact label="Allowed">{models.allowed.join(', ')}</Fact>}
          </dl>
        </Details>
      )}
    </div>
  );
}

const MATCHES: [keyof RepoDelegationEscalation['match'], string][] = [
  ['paths', 'Files'],
  ['labels', 'Labels'],
  ['change_kind', 'Kinds of change'],
  ['trigger', 'Started by'],
];

function Escalation({ escalation }: { escalation: RepoDelegationEscalation }) {
  const { match, max_autonomy: level, approvals, ceiling_matrix: ceiling } = escalation;
  const matched = MATCHES.filter(([key]) => match[key]?.length);
  const taken = (ceiling ?? []).filter((a) => a.source === 'escalation');
  const count = approvals?.count ?? 1;
  return (
    <dl>
      {matched.length === 0 && <Fact label="Applies to">Any change</Fact>}
      {matched.map(([key, label]) => (
        <Fact key={key} label={label}>
          {key === 'paths' ? (
            <code className="text-code font-mono break-all">{match[key]?.join('\n')}</code>
          ) : (
            match[key]?.join(', ')
          )}
        </Fact>
      ))}
      {level && <Fact label="Highest level">{LEVELS[level]}</Fact>}
      {taken.length > 0 && (
        <Fact label="A person decides">{taken.map((a) => actionName(a.action)).join(', ')}</Fact>
      )}
      {approvals && (
        <Fact label="Approvals needed">
          {`At least ${countWord(count)}`}
          {approvals.member_of && `, from ${approvals.member_of}`}
          {approvals.min_permission && `, with at least ${approvals.min_permission} access`}
        </Fact>
      )}
    </dl>
  );
}
