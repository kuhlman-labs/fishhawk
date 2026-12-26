import { useState } from 'react';
import { api } from '@/api/client';
import type { AttentionItem } from '@/api/types';
import { DECISION_VERBS } from '@/attention/decision-verbs';
import { Button } from '@/components/ui/button';
import { countWord } from '@/lib/words';
import { Answers, CannotAnswer, Fact, FailureNotice, Question, TextArea, WorkLink } from './parts';
import { useAnswer } from './use-answer';

const FINAL = {
  amendment_already_decided: 'Someone already answered this.',
  amendment_lapsed: 'This request ended without an answer because the work moved on.',
};

/** An agent asks to change files the approved plan didn't list. */
export function FileRequestDecision({ item }: { item: AttentionItem }) {
  const [message, setMessage] = useState('');
  const { submitting, failure, send, returnToQueue } = useAnswer(FINAL);

  const paths = item.context.requested_paths ?? [];
  const { run_id: runId, amendment_id: amendmentId } = item;
  // Fail closed: never build a URL from a missing id or ask about unnamed files.
  if (!runId || !amendmentId) {
    return (
      <CannotAnswer>
        Fishhawk didn&apos;t say which work this belongs to, so no answer can be recorded.
      </CannotAnswer>
    );
  }
  if (paths.length === 0) {
    return (
      <CannotAnswer>
        Fishhawk didn&apos;t say which files this covers, so no answer can be recorded.
      </CannotAnswer>
    );
  }

  const files = paths.length === 1 ? 'file' : 'files';
  const [allow, deny] = DECISION_VERBS.scope_amendment;

  const answer = (decision: 'approve' | 'deny') =>
    send(
      () =>
        api.decideScopeAmendment(runId, amendmentId, {
          decision,
          reason: message.trim() || undefined,
        }),
      () =>
        returnToQueue(
          `${decision === 'approve' ? 'Allowed' : 'Denied'} ${countWord(paths.length)} more ${files} for "${item.title}".`,
        ),
    );

  return (
    <article className="space-y-6">
      <Question
        title={`Let the agent change ${countWord(paths.length)} more ${files}?`}
        item={item}
      >
        <p>
          The approved plan for &ldquo;{item.title}&rdquo; didn&apos;t include{' '}
          {paths.length === 1 ? 'this file' : 'these files'}.
        </p>
      </Question>

      <ul aria-label="Requested files" className="bg-surface space-y-2 rounded-lg px-4 py-3">
        {paths.map((p) => (
          <li key={`${p.operation}:${p.path}`} className="flex flex-wrap gap-x-3">
            <span className="text-muted w-16">{p.operation === 'create' ? 'Add' : 'Change'}</span>
            <code className="text-code font-mono break-all">{p.path}</code>
          </li>
        ))}
      </ul>

      <dl>
        <Fact label="Agent's reason">{item.context.reason || 'None given.'}</Fact>
        <Fact label="Biggest risk">Unknown. Fishhawk has no risk assessment for this request.</Fact>
        <Fact label="Not checked">The change itself. This request shows file names only.</Fact>
      </dl>

      <FailureNotice failure={failure} />

      {(!failure || failure.canAnswer) && (
        <div className="space-y-4">
          <TextArea
            id="message"
            label="Message to the agent (optional)"
            help="The agent is told to follow this, whichever answer you choose."
            value={message}
            onChange={setMessage}
            disabled={submitting}
          />
          <Answers submitting={submitting} hint="You can't undo this here.">
            <Button
              variant="primary"
              size="touch"
              data-decision-verb={allow}
              disabled={submitting}
              onClick={() => answer('approve')}
            >
              {allow} {paths.length === 1 ? 'this file' : 'these files'}
            </Button>
            <Button
              variant="secondary"
              size="touch"
              data-decision-verb={deny}
              disabled={submitting}
              onClick={() => answer('deny')}
            >
              {deny}
            </Button>
          </Answers>
        </div>
      )}
      <WorkLink item={item} />
    </article>
  );
}
