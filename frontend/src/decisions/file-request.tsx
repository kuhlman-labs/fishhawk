import { useState } from 'react';
import { Link, useNavigate } from 'react-router';
import { api, ApiClientError } from '@/api/client';
import type { AttentionItem } from '@/api/types';
import { DECISION_VERBS } from '@/attention/decision-verbs';
import { Button } from '@/components/ui/button';
import { Notice } from '@/components/ui/notice';
import { PageTitle } from '@/components/ui/page-title';
import { countWord, waitedFor } from '@/lib/words';
import type { DecidedState } from './decision-path';

type Answer = 'approve' | 'deny';

interface Failure {
  message: string;
  /** False when another answer can't succeed, so the buttons go away. */
  canAnswer: boolean;
  code?: string;
}

function describeFailure(error: unknown): Failure {
  if (!(error instanceof ApiClientError)) {
    // The request may have reached the server before the connection failed.
    return {
      message:
        "Couldn't confirm that your answer was recorded. Reload the page to see whether this is still waiting.",
      canAnswer: false,
    };
  }
  const code = error.body?.error;
  switch (code) {
    case 'amendment_already_decided':
      return {
        message: 'Someone already answered this. Your answer was not recorded.',
        canAnswer: false,
        code,
      };
    case 'amendment_lapsed':
      return {
        message:
          'This request ended without an answer because the work moved on. Your answer was not recorded.',
        canAnswer: false,
        code,
      };
    default:
      return {
        message: `Your answer was not recorded. ${error.body?.message ?? 'The server gave no reason.'}`,
        canAnswer: true,
        code: code ?? String(error.status),
      };
  }
}

function Fact({ label, children }: { label: string; children: string }) {
  return (
    <div className="border-line grid gap-x-4 border-t py-3 sm:grid-cols-[9rem_1fr]">
      <dt className="text-muted">{label}</dt>
      <dd className="break-words whitespace-pre-wrap">{children}</dd>
    </div>
  );
}

/** An agent asks to change files the approved plan didn't list. */
export function FileRequestDecision({ item }: { item: AttentionItem }) {
  const navigate = useNavigate();
  const [message, setMessage] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [failure, setFailure] = useState<Failure | null>(null);

  const paths = item.context.requested_paths ?? [];
  const { run_id: runId, amendment_id: amendmentId } = item;
  // Fail closed: never build a URL from a missing id or ask about unnamed files.
  if (!runId || !amendmentId || paths.length === 0) {
    return (
      <div className="space-y-4">
        <PageTitle>This request can&apos;t be answered here</PageTitle>
        <p>
          Fishhawk didn&apos;t say{' '}
          {paths.length === 0 ? 'which files it covers' : 'which work it belongs to'}, so no answer
          can be recorded.
        </p>
      </div>
    );
  }

  const files = paths.length === 1 ? 'file' : 'files';
  const waited = waitedFor(item.since);
  const [allow, deny] = DECISION_VERBS.scope_amendment;

  async function answer(decision: Answer) {
    if (submitting) return;
    setSubmitting(true);
    setFailure(null);
    try {
      await api.decideScopeAmendment(runId!, amendmentId!, {
        decision,
        reason: message.trim() || undefined,
      });
    } catch (error) {
      setFailure(describeFailure(error));
      setSubmitting(false);
      return;
    }
    const state: DecidedState = {
      decided: `${decision === 'approve' ? 'Allowed' : 'Denied'} ${countWord(paths.length)} more ${files} for "${item.title}".`,
    };
    navigate('/', { state });
  }

  return (
    <article className="space-y-6">
      <div className="space-y-3">
        <PageTitle>
          Let the agent change {countWord(paths.length)} more {files}?
        </PageTitle>
        <p>
          The approved plan for &ldquo;{item.title}&rdquo; didn&apos;t include{' '}
          {paths.length === 1 ? 'this file' : 'these files'}.
        </p>
        <p className="text-small text-muted">
          {item.repo}
          {waited && `, waiting ${waited}`}
        </p>
      </div>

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

      {failure && (
        <Notice tone="failed">
          {failure.message}
          {failure.code && (
            <span className="text-code text-muted block font-mono">{failure.code}</span>
          )}
        </Notice>
      )}

      {(!failure || failure.canAnswer) && (
        <div className="space-y-4">
          <label className="block">
            Message to the agent (optional)
            <textarea
              value={message}
              onChange={(event) => setMessage(event.target.value)}
              disabled={submitting}
              rows={2}
              aria-describedby="message-help"
              className="border-control bg-page focus-visible:outline-ink mt-1 block w-full rounded-lg border px-3 py-2 focus-visible:outline-2 focus-visible:outline-offset-3"
            />
          </label>
          <p id="message-help" className="text-small text-muted">
            The agent is told to follow this, whichever answer you choose.
          </p>
          <div className="flex flex-wrap items-center gap-3">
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
            <span role="status" className="text-small text-muted">
              {submitting ? 'Recording your answer…' : "You can't undo this here."}
            </span>
          </div>
        </div>
      )}

      <p>
        <Link to={item.detail_path} className="text-muted underline underline-offset-4">
          Open the work behind this request
        </Link>
      </p>
    </article>
  );
}
