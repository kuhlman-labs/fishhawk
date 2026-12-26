import { useState } from 'react';
import { api } from '@/api/client';
import type { AttentionItem } from '@/api/types';
import { DECISION_VERBS } from '@/attention/decision-verbs';
import { Button } from '@/components/ui/button';
import { countWord } from '@/lib/words';
import { Answers, CannotAnswer, Fact, FailureNotice, Question, TextArea, WorkLink } from './parts';
import { useAnswer } from './use-answer';

const checks = (n: number) => (n === 1 ? 'check' : 'checks');

function skippedText(skipped: number | undefined): string {
  if (skipped === undefined) return 'Unknown. The number of skipped checks was not recorded.';
  if (skipped === 0) return 'No checks were skipped.';
  return `${skipped} ${checks(skipped)} ${skipped === 1 ? 'was' : 'were'} skipped.`;
}

/** Acceptance checks failed, and a person decides whether the work may continue. */
export function AcceptanceDecision({ item }: { item: AttentionItem }) {
  const [checked, setChecked] = useState('');
  const [acknowledged, setAcknowledged] = useState(false);
  const { submitting, failure, send, returnToQueue } = useAnswer();

  if (!item.run_id) {
    return (
      <CannotAnswer>
        Fishhawk didn&apos;t say which work this belongs to, so no answer can be recorded.
      </CannotAnswer>
    );
  }
  const runId = item.run_id;
  const { criteria_failed: failed, criteria_skipped: skipped, failed_criteria } = item.context;
  const failedCount = failed ?? 0;
  // The server refuses an answer that doesn't acknowledge recorded failures.
  const mustAcknowledge = failedCount > 0;
  const ready = !!checked.trim() && (!mustAcknowledge || acknowledged);
  const [accept] = DECISION_VERBS.acceptance_disposition;
  const what = mustAcknowledge
    ? `with ${countWord(failedCount)} failed ${checks(failedCount)}`
    : 'despite its failed result';

  return (
    <article className="space-y-6">
      <Question title={`Accept this work ${what}?`} item={item}>
        <p>
          The finished work for &ldquo;{item.title}&rdquo; didn&apos;t pass its acceptance checks.
        </p>
      </Question>

      <section aria-label="Failed checks" className="bg-surface rounded-lg px-4 py-3">
        {failed_criteria?.length ? (
          <ul className="space-y-2">
            {failed_criteria.map((c) => (
              <li key={c.id} className="break-words">
                <span className="text-failed font-semibold">
                  <span aria-hidden>✕ </span>Failed
                </span>{' '}
                <code className="text-code font-mono">{c.id}</code>
                {c.path && (
                  <span className="text-code text-muted block font-mono break-all">
                    {[c.method, c.path].filter(Boolean).join(' ')}
                    {c.status ? ` returned ${c.status}` : ''}
                  </span>
                )}
              </li>
            ))}
          </ul>
        ) : (
          "Fishhawk didn't record which checks failed. Open the work before you decide."
        )}
      </section>

      <dl>
        <Fact label="Biggest risk">
          Unknown. Fishhawk doesn&apos;t assess what a failed check would affect.
        </Fact>
        <Fact label="Not checked">{skippedText(skipped)}</Fact>
      </dl>

      <FailureNotice failure={failure} />

      {(!failure || failure.canAnswer) && (
        <div className="space-y-4">
          <TextArea
            id="checked"
            label="What did you check?"
            value={checked}
            onChange={setChecked}
            disabled={submitting}
          />
          {mustAcknowledge && (
            <label className="flex min-h-11 items-center gap-3">
              <input
                type="checkbox"
                checked={acknowledged}
                onChange={(event) => setAcknowledged(event.target.checked)}
                disabled={submitting}
                className="accent-ink focus-visible:outline-ink size-5 focus-visible:outline-2 focus-visible:outline-offset-3"
              />
              I accept that {countWord(failedCount)} {checks(failedCount)} failed
            </label>
          )}
          <Answers
            submitting={submitting}
            hint={
              ready
                ? "You can't undo this here."
                : mustAcknowledge
                  ? 'Say what you checked and tick the box first.'
                  : 'Say what you checked first.'
            }
          >
            <Button
              variant="primary"
              size="touch"
              data-decision-verb={accept}
              disabled={submitting || !ready}
              onClick={() =>
                ready &&
                send(
                  () =>
                    api.arbitrateAcceptance(runId, {
                      reason: checked.trim(),
                      acknowledge_failed_criteria: acknowledged,
                    }),
                  () => returnToQueue(`Accepted "${item.title}" ${what}.`),
                )
              }
            >
              {accept} this work
            </Button>
          </Answers>
          <p className="text-muted">
            If it shouldn&apos;t go ahead, leave this unanswered. The work stays stopped here until
            someone accepts it or it is fixed.
          </p>
        </div>
      )}
      <WorkLink item={item} />
    </article>
  );
}
