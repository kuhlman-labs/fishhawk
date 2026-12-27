import type { RepoDelegation } from '@/api/captain';
import type { AsyncState } from '@/api/use-async';
import { Notice } from '@/components/ui/notice';
import { TextLink } from '@/components/ui/text-link';
import { Fact } from '@/decisions/parts';
import { countWord, listWords, plainId } from '@/lib/words';
import { actionName, combinedAnswers } from './limit-words';
import { Loaded } from './loaded';

/** What agents may do without a person, across every kind of work in the rules. */
export function LimitsSummary({
  state,
  limitsPath,
}: {
  state: AsyncState<RepoDelegation>;
  limitsPath: string;
}) {
  return (
    <Loaded
      state={state}
      loading="Loading agent limits…"
      failed="Agent limits didn't load, so this page can't say what agents may do alone."
    >
      {(view) =>
        view.workflows.length === 0 ? (
          <p>The rules don&apos;t describe any kind of work, so there are no agent limits.</p>
        ) : (
          <div className="space-y-4">
            <Unconfirmed view={view} />
            <dl>
              {combinedAnswers(view.workflows).map(({ action, answers }) => (
                <Fact key={action} label={actionName(action)}>
                  {answers.map(({ answer, workflows }) => (
                    <span key={answer} className="mb-1 block last:mb-0">
                      {answer}
                      {workflows.length < view.workflows.length && (
                        <span className="text-small text-muted block">
                          {`For ${listWords(workflows.map(plainId))}`}
                        </span>
                      )}
                    </span>
                  ))}
                </Fact>
              ))}
            </dl>
            <p className="text-small text-muted">{exceptions(view)}</p>
            <p>
              <TextLink to={limitsPath}>Confirm or lower these limits</TextLink>
            </p>
          </div>
        )
      }
    </Loaded>
  );
}

function exceptions(view: RepoDelegation): string {
  const stricter = view.workflows.filter((w) => w.escalations?.length).length;
  return [
    stricter > 0 &&
      `${stricter === 1 ? 'One kind' : 'Some kinds'} of work can have stricter limits for certain changes.`,
    'A single step can also set its own limits, which are not included here.',
  ]
    .filter(Boolean)
    .join(' ');
}

/** Says whether the captain stands behind these limits. Silence is never a yes. */
function Unconfirmed({ view }: { view: RepoDelegation }) {
  const summary = view.confirmation;
  if (!summary || summary.unavailable) {
    return (
      <Notice tone="warning">
        Fishhawk can&apos;t say whether the captain has confirmed these limits.
      </Notice>
    );
  }
  const n = summary.unconfirmed_workflows.length;
  if (n > 0) {
    return (
      <Notice tone="warning">
        The captain hasn&apos;t confirmed the limits for{' '}
        {n === view.workflows.length && n > 1
          ? 'any kind of work'
          : `${countWord(n)} ${n === 1 ? 'kind' : 'kinds'} of work: ${listWords(summary.unconfirmed_workflows.map(plainId))}`}
        .
      </Notice>
    );
  }
  return (
    <p>
      {summary.captain
        ? 'The captain has confirmed these limits.'
        : 'There is no captain to confirm these limits.'}
    </p>
  );
}
