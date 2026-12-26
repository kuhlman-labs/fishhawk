import { useState } from 'react';
import { api } from '@/api/client';
import type { AttentionItem, ScopeCompletenessDecision } from '@/api/types';
import { DECISION_VERBS } from '@/attention/decision-verbs';
import { Button } from '@/components/ui/button';
import { Answers, CannotAnswer, Fact, FailureNotice, Question, TextArea, WorkLink } from './parts';
import { beforeSending, OutdatedError, useAnswer } from './use-answer';

const FINAL = {
  stage_not_parked: 'This is no longer waiting. Someone may have answered it.',
  amend_budget_exhausted: 'This work has already been given more files as often as it may.',
};

/** The finished change doesn't match its plan, or needs files outside it to build. */
export function IncompleteChangeDecision({ item }: { item: AttentionItem }) {
  const [reason, setReason] = useState('');
  const { submitting, failure, send, returnToQueue } = useAnswer(FINAL);
  const { run_id: runId, context } = item;
  const missing = context.missing_paths ?? [];
  const assertions = context.unsatisfied_assertions ?? [];
  const needed = context.build_required_paths ?? [];
  if (!runId || missing.length + assertions.length + needed.length === 0) {
    return (
      <CannotAnswer>
        Fishhawk couldn&apos;t read what is missing, so no answer can be recorded. Reload the page
        to try again.
      </CannotAnswer>
    );
  }

  // The server refuses to accept a change that can't build, so don't offer it.
  const needsFiles = needed.length > 0;
  const text = reason.trim();
  const [accept, allow, reject] = DECISION_VERBS.scope_completeness;
  const answer = (decision: ScopeCompletenessDecision['decision'], done: string) =>
    send(
      async () => {
        // The answer applies to whatever waits when it arrives, so check that it
        // is still what this page shows.
        const queue = await beforeSending(() => api.listAttention({ limit: 500 }));
        const now = queue.items.find((other) => other.id === item.id);
        if (!now || JSON.stringify(now.context) !== JSON.stringify(context)) {
          throw new OutdatedError(
            'What is missing has changed, or this is no longer waiting. Reload the page.',
          );
        }
        return api.decideScopeCompleteness(runId, {
          decision,
          reason: text,
          ...(decision === 'amend' && {
            paths: needed.map((path) => ({ path, operation: 'modify' as const })),
          }),
        });
      },
      () => returnToQueue(`${done} for "${item.title}".`),
    );

  return (
    <article className="space-y-6">
      <Question
        title={
          needsFiles
            ? `Let the agent change ${needed.length === 1 ? 'one more file' : 'more files'}?`
            : 'Accept this change as it is?'
        }
        item={item}
      >
        <p>
          {needsFiles
            ? `The change for "${item.title}" can't build without files outside its plan.`
            : `The change for "${item.title}" left out something its plan promised.`}
        </p>
      </Question>

      <dl>
        {needed.length > 0 && <Fact label="Files it needs">{needed.join('\n')}</Fact>}
        {missing.length > 0 && (
          <Fact label="Planned files it didn't change">{missing.join('\n')}</Fact>
        )}
        {assertions.length > 0 && (
          <Fact label="Promises it didn't keep">
            {assertions.map((a) => `${a.path}: ${a.type} "${a.literal}"`).join('\n')}
          </Fact>
        )}
        <Fact label="Biggest risk">
          {needsFiles
            ? 'Unknown. Fishhawk has no risk assessment for these files.'
            : 'Unknown. Fishhawk has no risk assessment for what is missing.'}
        </Fact>
      </dl>

      <FailureNotice failure={failure} />
      {(!failure || failure.canAnswer) && (
        <div className="space-y-4">
          <TextArea
            id="reason"
            label="What did you check?"
            help="This is kept in the record with your answer."
            value={reason}
            onChange={setReason}
            disabled={submitting}
          />
          <Answers
            submitting={submitting}
            hint={text ? "You can't undo this here." : 'Say what you checked first.'}
          >
            {needsFiles ? (
              <Button
                variant="primary"
                data-decision-verb={allow}
                disabled={submitting || !text}
                onClick={() => text && answer('amend', 'Allowed more files')}
              >
                {allow} {needed.length === 1 ? 'this file' : 'these files'}
              </Button>
            ) : (
              <Button
                variant="primary"
                data-decision-verb={accept}
                disabled={submitting || !text}
                onClick={() => text && answer('exempt', 'Accepted the change')}
              >
                {accept} as it is
              </Button>
            )}
            <Button
              variant="secondary"
              data-decision-verb={reject}
              disabled={submitting || !text}
              onClick={() => text && answer('fail', 'Rejected the change')}
            >
              {reject} change
            </Button>
          </Answers>
        </div>
      )}
      <WorkLink item={item} />
    </article>
  );
}
