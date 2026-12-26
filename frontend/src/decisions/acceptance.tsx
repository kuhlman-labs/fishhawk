import type { AttentionItem } from '@/api/types';
import { Notice } from '@/components/ui/notice';
import { countWord } from '@/lib/words';
import { Fact, Question, WorkLink } from './parts';

const checks = (n: number) => (n === 1 ? 'check' : 'checks');

function skippedText(skipped: number | undefined): string {
  if (skipped === undefined) return 'Unknown. The number of skipped checks was not recorded.';
  if (skipped === 0) return 'No checks were skipped.';
  return `${skipped} ${checks(skipped)} ${skipped === 1 ? 'was' : 'were'} skipped.`;
}

/** Acceptance checks failed, and a person decides whether the work may continue. */
export function AcceptanceDecision({ item }: { item: AttentionItem }) {
  const { criteria_failed: failed, criteria_skipped: skipped, failed_criteria } = item.context;
  const failedCount = failed ?? 0;
  const what =
    failedCount > 0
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

      {/* The server refuses this answer from a browser session, on purpose. */}
      <Notice>
        You can&apos;t accept this in the browser. It takes an access token that is allowed to
        approve work, for example in your agent session. If the work shouldn&apos;t go ahead, leave
        it: it stays stopped until someone accepts it or it is fixed.
      </Notice>
      <WorkLink item={item} />
    </article>
  );
}
